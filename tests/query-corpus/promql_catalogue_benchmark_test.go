// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/stream"
)

const (
	promWideMarker   = "promql-catalogue-v1"
	promWideHost     = "promql-catalogue"
	promWideContexts = 32
	promWideDims     = 64
	promWideSlots    = 3600
)

var promGroupWidth = flag.Bool("promql.group-width", false, "benchmark one multi-page chart with all 2,048 dimensions selected")

func promWideStorageMarker() string {
	if *promGroupWidth {
		return "promql-group-multipage-v1"
	}
	return promWideMarker
}

func promWideContext(i int) string   { return fmt.Sprintf("corpus.width_%02d", i) }
func promWideDimension(i int) string { return fmt.Sprintf("d%02d", i) }

// Values vary within disjoint integer intervals. The highest numbered series
// always ranks first, independently of the query engine or iteration order.
func promWideValue(series, slot int) int {
	return (1 << 21) + series*1024 + (promHistoryValue(series, slot, false) & 1023)
}

func seedPromWide(b *testing.B, charts, dimensions int) {
	conn := connect(b, promWideHost, guid(8700), stream.CapsLive)
	for c := 0; c < charts; c++ {
		name := promWideContext(c)
		conn.DefineChart(stream.Chart{ID: name, Context: name, Title: "Generated catalogue", Family: "fixture", Units: "units", UpdateEvery: 1})
		dims := make([]string, dimensions)
		for d := range dims {
			dims[d] = promWideDimension(d)
			conn.Dimension(dims[d], "absolute", 1, 1)
		}
		for i := 1; i <= promWideSlots; i++ {
			conn.Begin2(name, 1, int64(promEpoch+i))
			for d, dim := range dims {
				conn.Set2(dim, strconv.Itoa(promWideValue(c*dimensions+d, i)), stream.FlagNotAnomalous)
			}
			conn.End2()
		}
		if err := conn.Flush(); err != nil {
			b.Fatal(err)
		}
		if _, err := td.WaitStoredRetention(promWideHost, name, promEpoch+1, promEpoch+promWideSlots, 30*time.Second); err != nil {
			b.Fatal(err)
		}
	}
	if err := td.Restart(); err != nil {
		b.Fatal(err)
	}
	promWideGenerated = true
}

func checkWideResult(b *testing.B, doc map[string]any, want []int, ranked bool) {
	b.Helper()
	data, ok := doc["data"].(map[string]any)
	if !ok || doc["status"] != "success" || data["resultType"] != "vector" || doc["warnings"] != nil || doc["infos"] != nil {
		b.Fatal("expected a successful instant-vector response without diagnostics")
	}
	rows, ok := data["result"].([]any)
	if !ok || len(rows) != len(want) {
		b.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	byID := make(map[[2]string]int, len(want))
	for _, i := range want {
		byID[[2]string{promWideContext(i / promWideDims), promWideDimension(i % promWideDims)}] = i
	}
	for pos, r := range rows {
		row := r.(map[string]any)
		labels := row["metric"].(map[string]any)
		context, _ := labels["netdata_context"].(string)
		dim, _ := labels["netdata_dimension_id"].(string)
		key := [2]string{context, dim}
		i, ok := byID[key]
		if !ok || labels["netdata_host_name"] != promWideHost || labels["__name__"] != context || (ranked && i != want[pos]) {
			b.Fatalf("unexpected series at position %d: %v", pos, key)
		}
		delete(byID, key)
		point, ok := row["value"].([]any)
		if !ok || len(point) != 2 || point[0] != float64(promEpoch+promWideSlots) || point[1] != strconv.Itoa(promWideValue(i, promWideSlots)) {
			b.Fatalf("series %d has unexpected sample %v", i, point)
		}
	}
}

// Short history keeps the work of catalogue traversal and result width visible.
func BenchmarkPromQLWideCatalogue(b *testing.B) {
	charts, dimensions := promWideContexts, promWideDims
	if *promGroupWidth {
		charts, dimensions = 1, promWideContexts*promWideDims
	}
	if *promHistoryFrom == "" {
		seedPromWide(b, charts, dimensions)
	}
	if *promGroupWidth {
		b.Run("multi-page-average", func(b *testing.B) { benchmarkWideAverage(b, dimensions) })
		return
	}
	const selector = `{__name__=~"corpus[.]width_[0-9]+",netdata_host_name="promql-catalogue"}`
	all := make([]int, promWideContexts*promWideDims)
	for i := range all {
		all[i] = i
	}
	top := slices.Clone(all[len(all)-10:])
	slices.Reverse(top)
	for _, tc := range []struct {
		name, expr string
		want       []int
	}{
		{"selective", `{__name__="corpus.width_00",netdata_host_name="promql-catalogue",netdata_dimension_id="d08"}`, []int{8}},
		{"broad-empty", `{netdata_host_name="promql-catalogue",netdata_dimension_id="absent"}`, nil},
		{"ranking", "topk(10," + selector + ")", top},
		{"all-series", selector, all},
	} {
		b.Run(tc.name, func(b *testing.B) {
			params := url.Values{"query": {tc.expr}, "time": {strconv.Itoa(promEpoch + promWideSlots)}, "timeout": {"25s"}, "stats": {"all"}}
			req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, td.BaseURL+"/host/"+promWideHost+"/api/v1/query?"+params.Encode(), nil)
			if err != nil {
				b.Fatal(err)
			}
			req.Header.Set("Accept-Encoding", "identity")
			var elapsed time.Duration
			var visited, opened float64
			traversal := map[string]float64{
				"contextsVisited": 0, "contextsAdmitted": 0, "candidateContexts": 0,
				"instancesVisited": 0, "candidateInstances": 0, "candidateMetrics": 0, "aliasesEmitted": 0,
			}
			for i := 0; i < b.N; i++ {
				doc, code, took := benchmarkPromResponse(b, req, "timed")
				if code != http.StatusOK {
					b.Fatalf("HTTP %d: %v", code, doc["error"])
				}
				checkWideResult(b, doc, tc.want, tc.name == "ranking")
				elapsed += took
				stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
				sel := stats["selection"].(map[string]any)
				visited += sel["metricsVisited"].(float64)
				opened += sel["readersOpened"].(float64)
				for key := range traversal {
					traversal[key] += sel[key].(float64)
				}
			}
			b.ReportMetric(0, "ns/op")
			b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "mean-ns/http")
			b.ReportMetric(visited/float64(b.N), "metrics-visited/http")
			b.ReportMetric(opened/float64(b.N), "reader-opens/http")
			for key, total := range traversal {
				b.ReportMetric(total/float64(b.N), key+"/http")
			}
			b.ReportMetric(float64(len(tc.want)), "series/http")
		})
	}
}

// Collecting all dimensions of one chart at each tick puts their pages in shared extents.
func benchmarkWideAverage(b *testing.B, dimensions int) {
	const first, step = 600, 300
	const window = step + 1
	const selector = `{__name__="corpus.width_00",netdata_host_name="promql-catalogue"}`
	params := url.Values{"match[]": {selector}, "start": {strconv.Itoa(promEpoch + first)}, "end": {strconv.Itoa(promEpoch + promWideSlots)}}
	// The catalogue is sufficient for readiness and leaves metric pages cold.
	deadline := time.Now().Add(time.Minute)
	for {
		doc, err := td.HostJSON(promWideHost, "api/v1/series", params)
		rows, _ := doc["data"].([]any)
		if err == nil && doc["status"] == "success" && len(rows) == dimensions {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("catalogue published %d of %d dimensions: %v", len(rows), dimensions, err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	want := make(map[string]promExpected, dimensions)
	for dim := 0; dim < dimensions; dim++ {
		var row promExpected
		for tick := first; tick <= promWideSlots; tick += step {
			var sum int64
			for slot := tick - window + 1; slot <= tick; slot++ {
				sum += int64(promWideValue(dim, slot))
			}
			row.samples = append(row.samples, promSample{int64(promEpoch + tick), float64(sum) / window})
		}
		want[promWideDimension(dim)] = row
	}
	params.Del("match[]")
	params.Set("query", fmt.Sprintf("avg_over_time(%s[%ds])", selector, window))
	params.Set("step", strconv.Itoa(step))
	params.Set("tier", "0")
	params.Set("stats", "all")
	params.Set("timeout", "300s")
	req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, td.BaseURL+"/api/v1/query_range?"+params.Encode(), nil)
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	var elapsed time.Duration
	var pages float64
	for i := 0; i < b.N; i++ {
		doc, code, took := benchmarkPromResponse(b, req, "timed")
		if code != http.StatusOK {
			b.Fatalf("HTTP %d: %v", code, doc["error"])
		}
		checkPromRowsBy(b, doc, "matrix", want, false, func(labels map[string]any) string {
			if labels["netdata_host_name"] != promWideHost || labels["netdata_context"] != promWideContext(0) {
				b.Fatalf("unexpected grouped series %v", labels)
			}
			id, _ := labels["netdata_dimension_id"].(string)
			return id
		})
		stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
		tiers := stats["storage"].(map[string]any)["tiers"].([]any)
		pages += tiers[0].(map[string]any)["pageEncounters"].(float64)
		elapsed += took
	}
	b.ReportMetric(0, "ns/op")
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "mean-ns/http")
	b.ReportMetric(pages/float64(b.N), "page-encounters/http")
	b.ReportMetric(float64(dimensions*((promWideSlots-first)/step+1)), "values/http")
}
