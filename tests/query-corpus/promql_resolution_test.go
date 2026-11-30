// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"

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
