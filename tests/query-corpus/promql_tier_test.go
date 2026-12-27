// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"maps"
	"math"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/daemon"
	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

// Request five natural minute rows. The raw database count measures the
// underlying samples, while the view describes the returned rows.
// Class B: this branch @ 1cf8b45d7d62cbc02b0abdf27b1a10d08d4cbbbc,
// src/web/api/formatters/jsonwrap-v2.c:102-105,132-148,493-497.
func fiveMinuteDBStats(t *testing.T, child promChild, metric, dim string, end int64) (map[string]float64, int64) {
	t.Helper()
	after := end - 300
	params := daemon.DataParamsTier(metric, 1, after, end, 5, "average")
	params.Set("scope_nodes", child.id)
	params.Set("dimensions", dim)
	params.Set("options", "jsonwrap|raw|unaligned")
	doc, err := td.DataV3(child.name, params)
	if err != nil {
		t.Fatal(err)
	}
	if !assertSelectedTier(t, doc, 1) {
		t.Fatalf("minute query for %s on (%d,%d] used another tier", child.name, after, end)
	}
	retention := perTierRetention(t, doc)
	if !sliceRetentionCovers(retention, 0, after+1, end) || !sliceRetentionCovers(retention, 1, after+60, end) {
		t.Fatalf("%s: incomplete fine or minute retention on (%d,%d]: %v", child.name, after, end, retention)
	}
	stats, valid := strictDimensionStats(t, doc, "db", []string{dim}, []string{"cnt", "sum", "min", "max"})
	if !valid {
		t.Fatalf("missing raw database statistics for %s at %d", child.name, end)
	}
	points, _ := strictTierPoints(t, doc)
	return stats[dim], points[1]
}

func checkPromForcedTier(t *testing.T, children []promChild) {
	const first, last = promEpoch + 600, promEpoch + 900
	const expr = `count_over_time(corpus_pressure{netdata_host_name=~"promql-child-[12]",netdata_dimension_id="load"}[5m])`
	for _, tc := range []struct {
		kind  string
		times url.Values
		ticks []int64
	}{
		{"vector", url.Values{"time": {strconv.Itoa(last)}}, []int64{last}},
		{"matrix", url.Values{"start": {strconv.Itoa(first)}, "end": {strconv.Itoa(last)}, "step": {"300"}}, []int64{first, last}},
	} {
		// Both windows are dense and end before the first hourly record.
		for tier, count := range []float64{300, 5, 0} {
			t.Run(tc.kind+"-"+strconv.Itoa(tier), func(t *testing.T) {
				params := url.Values{"query": {expr}, "stats": {"all"}, "tier": {strconv.Itoa(tier)}}
				maps.Copy(params, tc.times)
				doc, err := td.PromQL("", tc.kind == "matrix", params)
				if err != nil {
					t.Fatal(err)
				}
				if tier == 2 {
					checkPromRows(t, doc, tc.kind, nil, false)
					onlyPromTierPoints(t, doc, -1)
					return
				}
				var row promExpected
				for _, tick := range tc.ticks {
					row.samples = append(row.samples, promSample{tick, count})
				}
				want := make(map[string]promExpected, len(children))
				for _, child := range children {
					want[child.name] = row
				}
				checkPromRows(t, doc, tc.kind, want, false)
				onlyPromTierPoints(t, doc, tier)
			})
		}
	}
}

func checkPromTierCounts(t *testing.T) {
	const metric, dim = "system.net", "InOctets"
	const step, first = 300, promEpoch + 600
	const last = first + 24*3600
	const slots = last - promEpoch + 300
	children := []promChild{{name: "promql-count-a", id: guid(8551)}, {name: "promql-count-b", id: guid(8552)}}
	for index, child := range children {
		ch := fixture.Series(metric, metric, promEpoch, slots, 1,
			func(i int) string { return strconv.Itoa(1 + (i*37+index)%127) },
			func(i int) string {
				// Each four-second group retains one, two, three or four samples.
				keep := 1 + ((i-1)/step+index)%4
				if (i-1)%4 < keep || i == slots {
					return stream.FlagNotAnomalous
				}
				return stream.FlagEmpty
			})
		ch.Dimensions[0].ID = dim
		ch.Dimensions[0].Algorithm = "incremental"
		pushLiveBurst(t, child.name, child.id, ch)
		if _, err := td.WaitStoredRetention(child.name, metric, ch.FirstT(), ch.LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	if err := td.Restart(); err != nil {
		t.Fatal(err)
	}

	const expr = `count_over_time(system_net{netdata_host_name=~"promql-count-(a|b)",netdata_dimension_id="InOctets"}[5m])`
	params := url.Values{"query": {expr}, "start": {strconv.Itoa(first)}, "end": {strconv.Itoa(last)},
		"step": {"300"}, "stats": {"all"}}
	want := make(map[string]promExpected, len(children))
	var minutePoints int64
	for index, child := range children {
		if _, err := td.WaitStoredRetention(child.name, metric, promEpoch+1, promEpoch+slots, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		var row promExpected
		for at := first; at <= last; at += step {
			// The left-open window contains 75 complete four-second groups.
			count := float64(75 * (1 + ((at-promEpoch)/step-1+index)%4))
			raw, points := fiveMinuteDBStats(t, child, metric, dim, int64(at))
			if raw["cnt"] != count {
				t.Fatalf("%s at %d: minute records represent %g samples, want %g", child.name, at, raw["cnt"], count)
			}
			minutePoints += points
			row.samples = append(row.samples, promSample{int64(at), count})
		}
		want[child.name] = row
	}

	doc, err := td.PromQL("", true, params)
	if err != nil {
		t.Fatal(err)
	}
	checkPromRows(t, doc, "matrix", want, false)
	data := doc["data"].(map[string]any)
	for _, raw := range data["result"].([]any) {
		labels := raw.(map[string]any)["metric"].(map[string]any)
		if labels["netdata_context"] != metric || labels["netdata_dimension_id"] != dim {
			t.Fatalf("unexpected count series labels: %v", labels)
		}
	}
	t.Logf("count audit: %d series x %d windows; ordinary fine points=%.0f; forced minute points=%d",
		len(children), (last-first)/step+1, onlyPromTierPoints(t, doc, 0), minutePoints)

	const at = promEpoch + 12*3600
	// Over six hours the four five-minute populations repeat 18 times. Every
	// expired minute and hour has a numeric record on this generated history.
	for tier, count := range []float64{18 * (75 + 150 + 225 + 300), 360, 6} {
		params := url.Values{"query": {`count_over_time(system_net{netdata_host_name=~"promql-count-(a|b)",netdata_dimension_id="InOctets"}[6h])`},
			"time": {strconv.Itoa(at)}, "tier": {strconv.Itoa(tier)}, "stats": {"all"}}
		for _, child := range children {
			want[child.name] = promExpected{samples: []promSample{{at, count}}}
		}
		doc, err := td.PromQL("", false, params)
		if err != nil {
			t.Fatal(err)
		}
		checkPromRows(t, doc, "vector", want, false)
		onlyPromTierPoints(t, doc, tier)
	}

	// Fine and minute data exist at the start, before the first hourly record.
	params.Set("tier", "2")
	params.Set("start", strconv.Itoa(first))
	params.Set("end", strconv.Itoa(first))
	doc, err = td.PromQL("", true, params)
	if err != nil {
		t.Fatal(err)
	}
	checkPromRows(t, doc, "matrix", nil, false)
	onlyPromTierPoints(t, doc, -1)
}

// A negative active tier requires zero points on every tier.
func onlyPromTierPoints(t *testing.T, doc map[string]any, active int) float64 {
	t.Helper()
	data := doc["data"].(map[string]any)
	storage := data["stats"].(map[string]any)["netdata"].(map[string]any)["storage"].(map[string]any)
	tiers := storage["tiers"].([]any)
	if len(tiers) < queryCorpusStorageTiers {
		t.Fatalf("query reported %d tier counters for %d configured tiers", len(tiers), queryCorpusStorageTiers)
	}
	var total float64
	for tier, raw := range tiers {
		points := raw.(map[string]any)["points"].(float64)
		if (points > 0) != (tier == active) {
			t.Fatalf("expected active tier %d, got %g points on tier %d", active, points, tier)
		}
		total += points
	}
	return total
}

func checkPromTierRateAmbiguity(t *testing.T) {
	const metric = "corpus.rounding_total"
	const first, last, step = promEpoch + 900, promEpoch + 1200, 300
	children := []promChild{{name: "promql-round-a", id: guid(8553)}, {name: "promql-round-b", id: guid(8554)}}
	// In units of 2^-28, both groups sum to 56 with extrema 4 and 24.
	// Two values in the first group and three in the second round to 1e-7 on tier 0.
	groups := [2][4]int{{4, 24, 12, 16}, {4, 24, 14, 14}}
	want := make(map[string]promExpected, len(children))
	for i, child := range children {
		ch := fixture.Series(metric, metric, promEpoch, 1800, 1, func(slot int) string {
			value := math.Ldexp(float64(groups[i][(slot-1)%4]), -28)
			return strconv.FormatFloat(value, 'f', -1, 64)
		}, notAnom)
		ch.Dimensions[0].Algorithm = "incremental"
		pushLiveBurst(t, child.name, child.id, ch)
		if _, err := td.WaitStoredRetention(child.name, metric, ch.FirstT(), ch.LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
		var row promExpected
		for at := first; at <= last; at += step {
			v, _ := promExpectedValue("rate", ch.Dimensions[0], at-promEpoch, step+1)
			if math.Abs(v-float64(2+i)*1e-7/4) > 1e-16 {
				t.Fatalf("%s: generated fine rate %.17g differs from the four-sample mean", child.name, v)
			}
			row.samples = append(row.samples, promSample{int64(at), v})
		}
		want[child.name] = row
	}
	if err := td.Restart(); err != nil {
		t.Fatal(err)
	}
	for _, child := range children {
		if _, err := td.WaitStoredRetention(child.name, metric, promEpoch+1, promEpoch+1800, 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	for at := int64(promEpoch + step); at <= last; at += step {
		a, _ := fiveMinuteDBStats(t, children[0], metric, "load", at)
		b, _ := fiveMinuteDBStats(t, children[1], metric, "load", at)
		if a["cnt"] != step || a["min"] >= a["max"] || !maps.Equal(a, b) {
			t.Fatalf("unmatched five-minute database statistics at %d: %v and %v", at, a, b)
		}
	}
	doc, err := promFineQuery("", true, url.Values{"query": {`rate(corpus_rounding_total{netdata_host_name=~"promql-round-(a|b)"}[301s])`},
		"start": {strconv.Itoa(first)}, "end": {strconv.Itoa(last)}, "step": {"300"}, "stats": {"all"}})
	if err != nil {
		t.Fatal(err)
	}
	checkPromRows(t, doc, "matrix", want, false)
	t.Logf("rate audit: %d equal five-minute database summaries per series; fine rates %.17g and %.17g; fine points=%.0f",
		(last-promEpoch)/step, want[children[0].name].samples[0].value, want[children[1].name].samples[0].value, onlyPromTierPoints(t, doc, 0))
}

func checkPromTierCountRestart(t *testing.T) {
	const metric, dim = "system.net", "InOctets"
	children := []promChild{{name: "promql-restart-a", id: guid(8555)}, {name: "promql-restart-b", id: guid(8556)}}
	// Stop 20 seconds into a minute. Only one series has gaps before the stop.
	// Both have the same last 40 seconds after the restart, including gaps.
	for _, part := range [][2]int{{1, 620}, {621, 1800}} {
		for index, child := range children {
			conn := connect(t, child.name, child.id, stream.CapsLive)
			conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Count boundaries", Family: "fixture", Units: "units", UpdateEvery: 1})
			conn.Dimension(dim, "incremental", 1, 1)
			for slot := part[0]; slot <= part[1]; slot++ {
				stamp := promEpoch + slot
				if index == 1 && slot == 1248 {
					stamp-- // Duplicate the previous timestamp and leave this second uncollected.
				}
				flags := stream.FlagNotAnomalous
				if slot > 600 && slot <= 660 && (slot > 620 || index == 1) && slot%2 != 0 {
					flags = stream.FlagEmpty
				}
				conn.Begin2(metric, 1, int64(stamp))
				conn.Set2(dim, strconv.Itoa(1+(slot-1)%17), flags)
				conn.End2()
			}
			if err := conn.Flush(); err != nil {
				t.Fatal(err)
			}
			if _, err := td.WaitStoredRetention(child.name, metric, promEpoch+1, int64(promEpoch+part[1]), 30*time.Second); err != nil {
				t.Fatal(err)
			}
		}
		if err := td.Restart(); err != nil {
			t.Fatal(err)
		}
	}
	const start, end = promEpoch + 900, promEpoch + 1500
	want := make(map[string]promExpected, len(children))
	for index, child := range children {
		if _, err := td.WaitStoredRetention(child.name, metric, promEpoch+1, promEpoch+1800, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		fine := 280 - 10*index // four full minutes, plus 20 or 10 before the stop and 20 after it.
		want[child.name] = promExpected{samples: []promSample{{start, float64(fine)}, {start + 300, 300}, {end, float64(300 - index)}}}
		crossing, _ := fiveMinuteDBStats(t, child, metric, dim, start)
		after, _ := fiveMinuteDBStats(t, child, metric, dim, start+300)
		repeated, _ := fiveMinuteDBStats(t, child, metric, dim, end)
		if after["cnt"] != 300 {
			t.Fatalf("%s: undisturbed five-minute window represents %g samples, want 300", child.name, after["cnt"])
		}
		t.Logf("count boundary audit: series %d, restart fine %d / minute %.0f; repeated-time control fine %d / minute %.0f",
			index+1, fine, crossing["cnt"], 300-index, repeated["cnt"])
	}
	const selector = `system_net{netdata_host_name=~"promql-restart-(a|b)",netdata_dimension_id="InOctets"}`
	doc, err := td.PromQL("", true, url.Values{"query": {"count_over_time(" + selector + "[5m])"},
		"start": {strconv.Itoa(start)}, "end": {strconv.Itoa(end)}, "step": {"300"}, "stats": {"all"}})
	if err != nil {
		t.Fatal(err)
	}
	checkPromRows(t, doc, "matrix", want, false)
	onlyPromTierPoints(t, doc, 0)

	// Both endpoints are present. The one-second start extrapolation gives the
	// same factor on both series even with one missing interior sample.
	for index, child := range children {
		total := 0
		for slot := 1201; slot <= 1500; slot++ {
			if index == 1 && slot == 1248 {
				continue
			}
			total += 1 + (slot-1)%17
		}
		want[child.name] = promExpected{samples: []promSample{{end, float64(total) * (1.0 / 300)}}}
	}
	doc, err = promFineQuery("", true, url.Values{"query": {"rate(" + selector + "[301s])"},
		"start": {strconv.Itoa(end)}, "end": {strconv.Itoa(end)}, "step": {"300"}, "stats": {"all"}})
	if err != nil {
		t.Fatal(err)
	}
	// The fleet metric name triggers Prometheus's advisory for a counter without a suffix.
	const info = `PromQL info: metric might not be a counter, name does not end in _total/_sum/_count/_bucket: "system_net" (1:6)`
	infos, ok := doc["infos"].([]any)
	if !ok || len(infos) != 1 || infos[0] != info {
		t.Fatalf("unexpected rate advisories: %v", doc["infos"])
	}
	delete(doc, "infos")
	checkPromRows(t, doc, "matrix", want, false)
	onlyPromTierPoints(t, doc, 0)
	t.Logf("integer rate audit: %.17g and %.17g", want[children[0].name].samples[0].value, want[children[1].name].samples[0].value)
}
