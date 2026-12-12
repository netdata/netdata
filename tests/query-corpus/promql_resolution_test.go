// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/daemon"
	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

// A single selector matches a per-second source and a per-minute source.
// Both have fine history. Their minute records live on different tier indices.
func checkPromAutomaticRoles(t *testing.T) {
	const metric, end = "corpus.resolution", promEpoch + 7230
	const selector = `corpus_resolution{netdata_host_name=~"promql-resolution-(1|60)"}`
	const average = "avg_over_time(" + selector + "[1h])"
	for i, cadence := range []int{1, 60} {
		host := "promql-resolution-" + strconv.Itoa(cadence)
		ch := fixture.Series(metric, metric, promEpoch, (end-promEpoch)/cadence, cadence,
			func(slot int) string { return strconv.Itoa(slot * cadence % 127) },
			func(int) string { return stream.FlagNotAnomalous })
		pushLiveBurst(t, host, guid(8559+i), ch)
		if _, err := td.WaitStoredRetention(host, metric, ch.FirstT(), ch.LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if err := td.Restart(); err != nil {
		t.Fatal(err)
	}
	for _, cadence := range []int{1, 60} {
		host := "promql-resolution-" + strconv.Itoa(cadence)
		last := int64(end - (end-promEpoch)%cadence)
		if _, err := td.WaitStoredRetention(host, metric, int64(promEpoch+cadence), last, 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	query := func(expr, scope, tier string) map[string]any {
		t.Helper()
		p := url.Values{"query": {expr}, "start": {strconv.Itoa(end - 900)}, "end": {strconv.Itoa(end)},
			"step": {"300"}, "stats": {"all"}}
		if tier != "" {
			p.Set("tier", tier)
		}
		doc, err := td.PromQL(scope, true, p)
		if err != nil || doc["status"] != "success" || doc["warnings"] != nil || doc["infos"] != nil {
			t.Fatalf("resolution query %s: %v, %v", expr, err, doc)
		}
		return doc
	}
	rows := func(doc map[string]any) []any { return doc["data"].(map[string]any)["result"].([]any) }
	for _, expr := range []string{average, selector + " - " + average} {
		got := rows(query(expr, "", ""))
		if len(got) != 2 {
			t.Fatalf("%s matched %d series, want both cadences", expr, len(got))
		}
		for _, tc := range []struct{ host, tier string }{{"promql-resolution-1", "1"}, {"promql-resolution-60", "0"}} {
			forced := query(expr, tc.host, tc.tier)
			want := rows(forced)
			if len(want) != 1 || (!reflect.DeepEqual(want[0], got[0]) && !reflect.DeepEqual(want[0], got[1])) {
				t.Fatalf("%s: automatic series differs from the forced minute cadence on %s", expr, tc.host)
			}
			index, _ := strconv.Atoi(tc.tier)
			onlyPromTierPoints(t, query(expr, tc.host, ""), index)
		}
	}

	const fast = "promql-resolution-1"
	// The range ends thirty seconds past a minute. Only the fine stream
	// contains the fresh gauge point. Preserve its value and collection time.
	for _, expr := range []string{selector, "timestamp(" + selector + ")"} {
		values := func(tier string) []any {
			t.Helper()
			rs := rows(query(expr, fast, tier))
			if len(rs) != 1 {
				t.Fatalf("%s: unexpected number of result series: %d", expr, len(rs))
			}
			return rs[0].(map[string]any)["values"].([]any)
		}
		auto, coarse, fine := values(""), values("1"), values("0")
		if len(auto) != 4 || len(coarse) != 4 || len(fine) != 4 ||
			!reflect.DeepEqual(auto[:3], coarse[:3]) || !reflect.DeepEqual(auto[3], fine[3]) || reflect.DeepEqual(fine[3], coarse[3]) {
			t.Fatalf("latest finer sample for %s: automatic %v, minute %v, fine %v", expr, auto, coarse, fine)
		}
	}
	const unsupported = "count_over_time(" + selector + "[1h])"
	control := query(unsupported, fast, "")
	if !reflect.DeepEqual(rows(control), rows(query(unsupported, fast, "0"))) {
		t.Fatal("unsupported range consumer changed the fine result")
	}
	onlyPromTierPoints(t, control, 0)
}

// The existing quota-driven 1/5/15-second store has genuinely rotated the
// two finer tiers. A five-second plan must retain the older 15-second prefix.
func checkPromRetainedPrefix(t *testing.T, dd *daemon.Daemon, last int64) {
	const host, step, width = "l4d-child", int64(c4dTier1Grouping), int64(25)
	const selector = `fixture_l4d{netdata_dimension_id="counter"}`
	tiers := c4DimensionRetention(t, dd, c4dContext, host, c4dCounterDim, last, 3)
	seam := tiers[1].FirstEntry
	first := (seam - 60) / step * step
	end := (tiers[0].FirstEntry + 90) / step * step
	if first-width <= tiers[2].FirstEntry || end <= seam || end > min(tiers[0].LastEntry, tiers[1].LastEntry) {
		t.Fatalf("no old, middle and fully retained regions on this grid: %+v", tiers)
	}
	params := url.Values{"query": {"avg_over_time(" + selector + "[25s])"}, "stats": {"all"},
		"start": {strconv.FormatInt(first, 10)}, "end": {strconv.FormatInt(end, 10)}, "step": {strconv.FormatInt(step, 10)}}
	doc, err := dd.PromQL(host, true, params)
	if err != nil {
		t.Fatal(err)
	}
	var want promExpected
	for tick := first; tick <= end; tick += step {
		var sum, records int64
		for ts := tick - width + 1; ts <= tick; ts++ {
			cadence := step
			if ts < seam {
				cadence = c4dTier2Granularity
			}
			if ts%cadence != 0 {
				continue
			}
			var bucket int64
			for i := ts - cadence + 1; i <= ts; i++ {
				bucket += c4CounterValue(i, c4dConditionEpoch, c4dCounterPeriod)
			}
			// The sawtooth's bucket means are integers at both cadences.
			sum += bucket / cadence
			records++
		}
		if records > 0 {
			want.samples = append(want.samples, promSample{tick, float64(sum) / float64(records)})
		}
	}
	checkPromRows(t, doc, "matrix", map[string]promExpected{host: want}, false)
	stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
	read := stats["storage"].(map[string]any)["tiers"].([]any)
	if len(read) < 3 {
		t.Fatalf("missing tier counters for the three-tier store: %v", read)
	}
	for i, tier := range read {
		points := tier.(map[string]any)["points"].(float64)
		if (points > 0) != (i == 1 || i == 2) {
			t.Fatalf("expected only five- and fifteen-second records, got %g points on tier %d", points, i)
		}
		t.Logf("tier %d delivered %.0f points", i, points)
	}
	t.Logf("checked %d generated averages across both retention boundaries", len(want.samples))
}

// A tier index survives a change in collection interval. Its older pages can
// be hourly even though the newest pages of that very same series are minutes.
func checkPromHistoricalCadence(t *testing.T) {
	const host, metric = "promql-cadence-change", "corpus.cadence"
	const transition, finish, slowEnd = promEpoch + 12*3600, promEpoch + 14*3600, promEpoch + 20*3600
	write := func(conn *stream.Conn, first, last, cadence int) {
		t.Helper()
		conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Cadence change", Family: "fixture", Units: "units", UpdateEvery: cadence})
		conn.Dimension("level", "absolute", 1, 1)
		for ts := first + cadence; ts <= last; ts += cadence {
			conn.Begin2(metric, cadence, int64(ts))
			conn.Set2("level", strconv.Itoa(1+(ts-promEpoch)/60%31), stream.FlagNotAnomalous)
			conn.End2()
		}
		if err := conn.Flush(); err != nil {
			t.Fatal(err)
		}
		if _, err := td.WaitStoredRetention(host, metric, promEpoch+60, int64(last), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	restart := func(end int) {
		t.Helper()
		if err := td.Restart(); err != nil {
			t.Fatal(err)
		}
		if _, err := td.WaitStoredRetention(host, metric, promEpoch+60, int64(end), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	check := func(start, end, step, window, tier int) {
		t.Helper()
		params := url.Values{"query": {"avg_over_time(corpus_cadence{netdata_dimension_id=\"level\"}[" + strconv.Itoa(window) + "s])"},
			"start": {strconv.Itoa(start)}, "end": {strconv.Itoa(end)}, "step": {strconv.Itoa(step)}, "stats": {"all"}}
		automatic, err := td.PromQL(host, true, params)
		if err != nil || automatic["status"] != "success" {
			t.Fatalf("automatic query: %v, %v", err, automatic["error"])
		}
		params.Set("tier", strconv.Itoa(tier))
		forced, err := td.PromQL(host, true, params)
		if err != nil || forced["status"] != "success" {
			t.Fatalf("forced tier %d: %v, %v", tier, err, forced["error"])
		}
		rows := automatic["data"].(map[string]any)["result"].([]any)
		if len(rows) != 1 || len(rows[0].(map[string]any)["values"].([]any)) != (end-start)/step+1 ||
			!reflect.DeepEqual(rows, forced["data"].(map[string]any)["result"]) {
			t.Fatalf("grid %d..%d: expected every evaluation to agree with forced tier %d", start, end, tier)
		}
		onlyPromTierPoints(t, automatic, tier)
	}
	conn := connect(t, host, guid(8561), stream.CapsLive)
	write(conn, promEpoch, transition, 60)
	write(conn, transition, finish, 1)
	restart(finish)
	check(promEpoch+3600, transition-3600, 60, 300, 0)
	check(transition+1800, finish-120, 60, 300, 1)
	check(transition-3600, transition+1800, 60, 300, 0)

	// Both minute and ten-minute records fit this window. Mixing them would
	// change the weights and the lower edge used to preserve the older span.
	conn = connect(t, host, guid(8561), stream.CapsLive)
	write(conn, finish, slowEnd, 10)
	restart(slowEnd)
	check(transition+3600, finish-600, 600, 3000, 0)
	check(finish-1800, finish+3600, 600, 3000, 0)
	check(finish+7200, slowEnd-1200, 600, 3000, 1)
}

func checkPromStoredSingleton(t *testing.T) {
	t.Run("first-record", func(t *testing.T) {
		checkStoppedPromPages(t, "promql-single-record", guid(8563), 1)
	})
	t.Run("prior-interval", func(t *testing.T) {
		checkStoppedPromPages(t, "promql-stored-interval", guid(8566), 3)
	})
}

// The first cold gauge page can recover its interval from earlier records.
func checkStoppedPromPages(t *testing.T, host, id string, firstPageMinutes int) {
	const metric = "corpus.singleton"
	const first = promEpoch + 60
	start := promEpoch + 1
	for _, minute := range []int{firstPageMinutes, firstPageMinutes + 1} {
		end := promEpoch + minute*60
		conn := connect(t, host, id, stream.CapsLive)
		conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Single record", Family: "fixture", Units: "units", UpdateEvery: 1})
		conn.Dimension("counter", "incremental", 1, 1)
		conn.Dimension("gauge", "absolute", 1, 1)
		for ts := start; ts <= end+1; ts++ {
			conn.Begin2(metric, 1, int64(ts))
			conn.Set2("counter", "2", stream.FlagNotAnomalous)
			conn.Set2("gauge", strconv.Itoa(ts-promEpoch), stream.FlagNotAnomalous)
			conn.End2()
		}
		if err := conn.Flush(); err != nil {
			t.Fatal(err)
		}
		ready := func() {
			t.Helper()
			if _, err := td.WaitStoredRetention(host, metric, promEpoch+1, int64(end+1), 30*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		ready()
		if err := td.Restart(); err != nil {
			t.Fatal(err)
		}
		ready()
		start = end + 2
		var want []any
		for tick := first; tick <= end; tick += 60 {
			want = append(want, []any{float64(tick), strconv.Itoa(tick)})
		}
		for _, dimension := range []string{"counter", "gauge"} {
			params := url.Values{"query": {`timestamp(corpus_singleton{netdata_dimension_id="` + dimension + `"})`},
				"start": {strconv.Itoa(first)}, "end": {strconv.Itoa(end)}, "step": {"60"}, "stats": {"all"}}
			doc, err := td.PromQL(host, true, params)
			if err != nil || doc["status"] != "success" {
				t.Fatalf("%s: %v, %v", dimension, err, doc["error"])
			}
			rows := doc["data"].(map[string]any)["result"].([]any)
			if len(rows) != 1 || !reflect.DeepEqual(rows[0].(map[string]any)["values"], want) {
				t.Fatalf("%s: got %v, want timestamps %v", dimension, rows, want)
			}
			tier := 1
			if dimension == "gauge" && firstPageMinutes == 1 {
				tier = 0 // The first cold gauge descriptor has no previous interval to inherit.
			}
			points := onlyPromTierPoints(t, doc, tier)
			bounds := c4DimensionRetention(t, td, metric, host, dimension, int64(end+1), 2)[1]
			if bounds.FirstEntry != int64(first) || bounds.LastEntry != int64(end) {
				t.Fatalf("%s: expected minute records %d..%d, got %+v", dimension, first, end, bounds)
			}
			t.Logf("%s: %d minute record(s), tier %d delivered %.0f positions", dimension, len(want), tier, points)
		}
	}
}
