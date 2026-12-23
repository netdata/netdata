// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/daemon"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

func counterGrid(t *testing.T, dd *daemon.Daemon, host, expr string, first, end int64) []float64 {
	t.Helper()
	values, _ := counterGridAtStep(t, dd, host, expr, first, end, 1)
	return values
}

func counterGridAtStep(t *testing.T, dd *daemon.Daemon, host, expr string, first, end, step int64) ([]float64, []any) {
	t.Helper()
	p := url.Values{"query": {expr}, "start": {strconv.FormatInt(first, 10)}, "end": {strconv.FormatInt(end, 10)},
		"step": {strconv.FormatInt(step, 10)}, "stats": {"all"}}
	doc, err := dd.PromQL(host, true, p)
	if err != nil || doc["status"] != "success" {
		t.Fatalf("%s: %v, %v", expr, err, doc["error"])
	}
	data := doc["data"].(map[string]any)
	rows := data["result"].([]any)
	if len(rows) != 1 {
		t.Fatalf("%s: got %d series", expr, len(rows))
	}
	points := rows[0].(map[string]any)["values"].([]any)
	if want := (end-first)/step + 1; int64(len(points)) != want {
		t.Fatalf("%s: %d evaluations, want %d", expr, len(points), want)
	}
	values := make([]float64, len(points))
	for i, raw := range points {
		pt := raw.([]any)
		value, err := strconv.ParseFloat(pt[1].(string), 64)
		if err != nil || pt[0].(float64) != float64(first+int64(i)*step) {
			t.Fatalf("%s: invalid point %v", expr, pt)
		}
		values[i] = value
	}
	return values, data["stats"].(map[string]any)["netdata"].(map[string]any)["storage"].(map[string]any)["tiers"].([]any)
}

// The submitted counter grows by exactly 20 units per second. Its level must
// conserve that volume across a handoff, independently of the query's anchor.
func checkPromRetainedCounter(t *testing.T, dd *daemon.Daemon, last int64) {
	const host, selector = "l4d-child", `fixture_l4d{netdata_dimension_id="rate"}`
	tiers := c4DimensionRetention(t, dd, c4dContext, host, c4dRateDim, last, 3)
	for idx, cadence := range []int64{c4dTier1Grouping, c4dTier2Granularity} {
		fineCadence := int64(1)
		if idx == 1 {
			fineCadence = c4dTier1Grouping
		}
		firstFine := tiers[idx].FirstEntry
		// These stored rollups and their record endpoints are on the epoch grid.
		lastOld := (firstFine - 1) / cadence * cadence
		firstFineOwned := firstFine
		if firstFine-fineCadence != lastOld {
			firstFineOwned = lastOld + cadence + fineCadence
		}
		start, end := lastOld-2*cadence, lastOld+3*cadence
		levels := counterGrid(t, dd, host, selector, start, end)
		timestamps := counterGrid(t, dd, host, "timestamp("+selector+")", start, end)
		generic := counterGrid(t, dd, host, "("+selector+") + 0", start, end)
		for offset := range levels {
			now := start + int64(offset)
			step := cadence
			if now >= firstFineOwned {
				step = fineCadence
			}
			wantTime := now / step * step
			wantGrowth := float64((wantTime - start) * c4dOldRate)
			if timestamps[offset] != float64(wantTime) || levels[offset]-levels[0] != wantGrowth ||
				generic[offset] != levels[offset] {
				t.Fatalf("tier %d handoff at %d: tick %d got time %.0f, growth %g, generic %g; want time %d, growth %g",
					idx, firstFine, now, timestamps[offset], levels[offset]-levels[0], generic[offset]-generic[0], wantTime, wantGrowth)
			}
		}
		// Class B edge extrapolation on the independently generated record times.
		// This branch @ 3b5fb9e5a00a20f1a3763798ac1cb7c6247863aa, src/crates/promql-engine/src/range_float.rs:132-160.
		const width = int64(90)
		checkIncrease := func(stop, step int64) []any {
			t.Helper()
			increases, read := counterGridAtStep(t, dd, host, "increase("+selector+"[90s])", start, stop, step)
			for i, got := range increases {
				tick := start + int64(i)*step
				var first, last, count int64
				for ts := tick - width + 1; ts <= tick; ts++ {
					step := cadence
					if ts >= firstFineOwned {
						step = fineCadence
					}
					if ts%step != 0 {
						continue
					}
					if count == 0 {
						first = ts
					}
					last = ts
					count++
				}
				spacing := float64(last-first) / float64(count-1)
				edge := func(gap int64) float64 {
					if float64(gap) >= 1.1*spacing {
						return spacing / 2
					}
					return float64(gap)
				}
				want := float64(c4dOldRate) * (float64(last-first) + edge(first-(tick-width)) + edge(tick-last))
				if math.Abs(got-want) > 1e-10 {
					t.Fatalf("tier %d handoff %d at %d: increase %g, want %g from %d endpoints", idx, firstFine, tick, got, want, count)
				}
			}
			return read
		}
		checkIncrease(end, 1)
		if idx == 1 && *promRequireAutoTiers {
			// Continue into fully retained base history to distinguish automatic choice from retention fallback.
			stop := (tiers[0].FirstEntry + width) / fineCadence * fineCadence
			read := checkIncrease(stop, fineCadence)
			for i, tier := range read {
				points := tier.(map[string]any)["points"].(float64)
				if (points > 0) != (i == 1 || i == 2) {
					t.Fatalf("automatic counter prefix: tier %d delivered %.0f positions", i, points)
				}
			}
			t.Logf("automatic counter prefix: checked %d increases at step %d", (stop-start)/fineCadence+1, fineCadence)
		}
		ownedEnd := lastOld + cadence
		if firstFine < ownedEnd {
			short := counterGrid(t, dd, host, "timestamp("+selector+")", start, firstFine)
			if got := short[len(short)-1]; got != float64(firstFine) {
				t.Fatalf("range ending before coarse bucket: got %.0f, want finest %d", got, firstFine)
			}
		}
		t.Logf("tier %d: first fine %d, previous coarse %d, checked %d projected levels and 90-second increases", idx, firstFine, lastOld, len(levels))
	}
}

func openPromTierFixture(t *testing.T, dir string, grouping int) *daemon.Daemon {
	t.Helper()
	d, err := daemon.Start(daemon.Options{Binary: netdataBinary, RunDir: dir, StorageTiers: 2, TierGrouping: [3]int{0, grouping}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.Stop(); err != nil {
			t.Error(err)
		}
	})
	return d
}

func waitPromFixtureTier(t *testing.T, d *daemon.Daemon, host, metric string, tier int, first, last int64) []daemon.Retention {
	t.Helper()
	limit := time.Now().Add(30 * time.Second)
	var seen []daemon.Retention
	for {
		params := daemon.DataParamsTier(metric, tier, last-5, last, 1, "average")
		params.Set("scope_nodes", host)
		doc, err := d.DataV3(host, params)
		if err == nil && doc["db"] != nil {
			seen = perTierRetention(t, doc)
			if len(seen) > tier && seen[tier].FirstEntry > 0 && seen[tier].FirstEntry <= first && seen[tier].LastEntry >= last {
				return seen
			}
		}
		if time.Now().After(limit) {
			t.Fatalf("%s: wanted tier %d over %d..%d, got %+v", metric, tier, first, last, seen)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func copyPromFixtureCatalogue(t *testing.T, from, to string) {
	t.Helper()
	for _, name := range []string{"netdata-meta.db", "context-meta.db"} {
		b, err := os.ReadFile(filepath.Join(from, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

// Assemble two stopped generated tiers so the fine first record lands inside
// a known five-second bucket, independently of where quota rotation falls.
func checkPromCounterBoundaryStates(t *testing.T) {
	const host = "promql-seam"
	const end = int64(promEpoch + 600 - promEpoch%5)
	const firstFine = end - 3
	kinds := []string{"complete", "partial", "empty", "missing", "changed"}
	seed := func(coarse bool, catalogue string) string {
		t.Helper()
		dir := t.TempDir()
		if catalogue != "" {
			cache := filepath.Join(dir, "cache")
			if err := os.Mkdir(cache, 0700); err != nil {
				t.Fatal(err)
			}
			copyPromFixtureCatalogue(t, catalogue, cache)
			// Archived dimensions are reattached only when they still have stored data.
			if err := os.CopyFS(filepath.Join(cache, "dbengine-tier1"), os.DirFS(filepath.Join(catalogue, "dbengine-tier1"))); err != nil {
				t.Fatal(err)
			}
		}
		d := openPromTierFixture(t, dir, 5)
		if catalogue != "" {
			for _, kind := range kinds {
				waitPromFixtureTier(t, d, host, "corpus.seam"+kind, 1, end-90, end-5)
			}
		}
		conn, err := stream.Connect(d.Addr, d.StreamKey, stream.HostInfo{Hostname: host, MachineGUID: guid(8562)}, stream.CapsLive)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for _, kind := range kinds {
			metric := "corpus.seam" + kind
			define := func(step int) {
				conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Counter boundary", Family: "fixture", Units: "units", UpdateEvery: step})
				conn.Dimension("volume", "incremental", 1, 1)
			}
			step := 1
			if !coarse && kind == "changed" {
				step = 2
			}
			define(step)
			first, last := firstFine, end+20
			if coarse {
				first = end - 100
			}
			if coarse && kind == "missing" {
				last = end + 3600
			}
			for ts := first; ts <= last; ts++ {
				if !coarse && kind == "changed" && ts == end+4 {
					step = 1
					define(step)
				}
				if step == 2 && (ts-first)%2 != 0 {
					continue
				}
				if coarse && kind == "missing" && ts > end-5 && ts < last-10 {
					continue
				}
				value, flags := "20", stream.FlagNotAnomalous
				if coarse && ts > end-5 && ts <= end {
					if kind == "empty" || kind == "partial" && ts < end-1 {
						flags = stream.FlagEmpty
					}
					if kind == "partial" {
						value = "100"
					}
				}
				conn.Begin2(metric, step, ts)
				conn.Set2("volume", value, flags)
				conn.End2()
			}
			if err := conn.Flush(); err != nil {
				t.Fatal(err)
			}
			waitPromFixtureTier(t, d, host, metric, 0, first, last)
		}
		if err := d.Stop(); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, "cache")
	}
	// Dimension UUIDs are allocated in the catalogue. Both histories must use the same ones.
	coarse := seed(true, "")
	fine := seed(false, coarse)
	run := t.TempDir()
	cache := filepath.Join(run, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	for name, src := range map[string]string{"dbengine": fine, "dbengine-tier1": coarse} {
		if err := os.CopyFS(filepath.Join(cache, name), os.DirFS(filepath.Join(src, name))); err != nil {
			t.Fatal(err)
		}
	}
	copyPromFixtureCatalogue(t, fine, cache)
	d := openPromTierFixture(t, run, 5)
	for _, kind := range kinds {
		t.Run(kind, func(t *testing.T) {
			metric := "corpus.seam" + kind
			waitPromFixtureTier(t, d, host, metric, 0, firstFine, end+20)
			waitPromFixtureTier(t, d, host, metric, 1, end-90, end-5)
			sel := "corpus_seam" + kind + `{netdata_dimension_id="volume"}`
			params := url.Values{"query": {"count_over_time(" + sel + "[1s])"}, "tier": {"1"}, "time": {strconv.FormatInt(end, 10)}, "stats": {"all"}}
			doc, err := d.PromQL(host, false, params)
			if err != nil || doc["status"] != "success" {
				t.Fatalf("boundary record: %v, %v", err, doc["error"])
			}
			data := doc["data"].(map[string]any)
			reads := data["stats"].(map[string]any)["netdata"].(map[string]any)["storage"].(map[string]any)["tiers"].([]any)
			points := reads[1].(map[string]any)["points"].(float64)
			hasValue := len(data["result"].([]any)) > 0
			wantValue := kind != "empty" && kind != "missing"
			if hasValue != wantValue || (points > 0) != (kind != "missing") {
				t.Fatalf("coarse boundary: has value %t, %.0f stored positions, want value %t and a stored slot %t", hasValue, points, wantValue, kind != "missing")
			}
			t.Logf("forced boundary: stored positions %.0f, numeric %t", points, hasValue)
			start, stop := end-5, end+5
			levels := counterGrid(t, d, host, sel, start, stop)
			times := counterGrid(t, d, host, "timestamp("+sel+")", start, stop)
			generic := counterGrid(t, d, host, sel+" + 0", start, stop)
			for i := range levels {
				ts := start + int64(i)
				wantTime, growth := start, int64(0)
				switch kind {
				case "complete", "partial":
					if ts >= end {
						rate := int64(20)
						if kind == "partial" {
							rate = 100
						}
						wantTime, growth = ts, 5*rate+(ts-end)*20
					}
				case "changed":
					if ts >= firstFine {
						wantTime = ts
						if ts <= end+3 {
							wantTime = firstFine + (ts-firstFine)/2*2
						}
						growth = (wantTime - start) * 20
					}
				default:
					if ts >= firstFine {
						wantTime, growth = ts, (ts-firstFine+1)*20
					}
				}
				if times[i] != float64(wantTime) || levels[i]-levels[0] != float64(growth) || generic[i] != levels[i] {
					t.Fatalf("tick %d: time %.0f, growth %g and generic %g; want time %d and growth %d", ts, times[i], levels[i]-levels[0], generic[i]-generic[0], wantTime, growth)
				}
			}
		})
	}
}
