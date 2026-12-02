// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Each output point represents exactly the same 60 submitted values on both APIs.
const (
	nativeBucket = 60
	nativePoints = 360
	nativeEnd    = promEpoch + promHistoryEnd
	nativeAfter  = nativeEnd - nativeBucket*nativePoints + 1
)

func nativeBaselineQuery(engine, shape string, hosts, ids []string) (string, url.Values) {
	if engine == "native" {
		return "/api/v2/data", url.Values{
			"scope_nodes": {strings.Join(ids, "|")}, "scope_contexts": {promGauge}, "dimensions": {"load"},
			"group_by": {"node,dimension"}, "aggregation": {"avg"}, "time_group": {shape},
			"after": {strconv.Itoa(nativeAfter)}, "before": {strconv.Itoa(nativeEnd)}, "points": {strconv.Itoa(nativePoints)},
			"tier": {"0"}, "options": {"unaligned,virtual-points,flip,jsonwrap,minify"}, "format": {"json"}, "timeout": {"25000"},
		}
	}
	match := "=~"
	if len(hosts) == 1 {
		match = "="
	}
	fn := shape
	if shape == "average" {
		fn = "avg"
	}
	expr := fmt.Sprintf(`%s_over_time({__name__=%q,netdata_host_name%s%q,netdata_dimension_id="load"}[%ds])`,
		fn, promGauge, match, strings.Join(hosts, "|"), nativeBucket)
	return "/api/v1/query_range", url.Values{
		"query": {expr}, "start": {strconv.Itoa(nativeAfter + nativeBucket - 1)}, "end": {strconv.Itoa(nativeEnd)},
		"step": {strconv.Itoa(nativeBucket)}, "tier": {"0"}, "timeout": {"25s"},
	}
}

func nativeBaselineRows(hosts []string, shape string) map[string]promExpected {
	want := make(map[string]promExpected, len(hosts))
	for child, host := range hosts {
		var row promExpected
		for end := nativeAfter + nativeBucket - 1; end <= nativeEnd; end += nativeBucket {
			var total int64
			for t := end - nativeBucket + 1; t <= end; t++ {
				total += int64(promHistoryValue(child+1, t-promEpoch, false))
			}
			value := float64(total)
			if shape == "average" {
				value /= nativeBucket
			}
			row.samples = append(row.samples, promSample{time: int64(end), value: value})
		}
		want[host] = row
	}
	return want
}

func checkNativeBaselineRows(b *testing.B, doc map[string]any, hosts, ids []string, want map[string]promExpected) {
	b.Helper()
	view := doc["view"].(map[string]any)
	columns := view["dimensions"].(map[string]any)["ids"].([]any)
	result := doc["result"].(map[string]any)
	labels, rows := result["labels"].([]any), result["data"].([]any)
	if view["update_every"] != float64(nativeBucket) || view["after"] != float64(nativeAfter) || view["before"] != float64(nativeEnd) ||
		len(columns) != len(hosts) || len(labels) != len(hosts)+1 || labels[0] != "time" || len(rows) != nativePoints {
		b.Fatal("native response has a different roster or evaluation grid")
	}
	seen := make(map[string]bool, len(hosts))
	for col, id := range columns {
		host := strings.TrimPrefix(labels[col+1].(string), "load,")
		index := slices.Index(hosts, host)
		if index < 0 || seen[host] || id != "load,"+ids[index] {
			b.Fatalf("unexpected or repeated native column %v (%s)", id, host)
		}
		seen[host] = true
		for i, raw := range rows {
			row := raw.([]any)
			p := want[host].samples[i]
			// The native formatter writes these magnitudes with up to seven decimals.
			if len(row) != len(labels) || row[0] != float64(p.time) || row[col+1] != math.Round(p.value*1e7)/1e7 {
				b.Fatalf("native bucket %d of %s did not return the generated value %v", p.time, host, p.value)
			}
		}
	}
	for tier, raw := range doc["db"].(map[string]any)["per_tier"].([]any) {
		points := raw.(map[string]any)["points"]
		if (points.(float64) > 0) != (tier == 0) {
			b.Fatalf("native tier %d read %v points", tier, points)
		}
	}
}

func BenchmarkPromQLNativeBaseline(b *testing.B) {
	hosts, ids := preparePromHistory(b)
	for _, shape := range []string{"average", "sum"} {
		for _, n := range []int{1, len(hosts)} {
			want := nativeBaselineRows(hosts[:n], shape)
			for _, engine := range []string{"native", "promql"} {
				b.Run(fmt.Sprintf("%s/%d-series/%s", shape, n, engine), func(b *testing.B) {
					path, params := nativeBaselineQuery(engine, shape, hosts[:n], ids[:n])
					req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, td.BaseURL+path+"?"+params.Encode(), nil)
					if err != nil {
						b.Fatal(err)
					}
					req.Close = true
					req.Header.Set("Accept-Encoding", "identity")
					var elapsed time.Duration
					var bodyBytes int64
					for i := 0; i < b.N; i++ {
						doc, status, took, size := benchmarkQueryResponse(b, req, "native-baseline")
						if status != http.StatusOK {
							b.Fatalf("%s returned HTTP %d", engine, status)
						}
						elapsed += took
						bodyBytes += int64(size)
						if engine == "native" {
							checkNativeBaselineRows(b, doc, hosts[:n], ids[:n], want)
						} else {
							checkPromRowsBy(b, doc, "matrix", want, false, func(labels map[string]any) string {
								host := labels["netdata_host_name"].(string)
								index := slices.Index(hosts[:n], host)
								if index < 0 || labels["netdata_host_id"] != ids[index] || labels["netdata_dimension_id"] != "load" {
									b.Fatalf("unexpected PromQL series for %s", host)
								}
								return host
							})
						}
					}
					b.ReportMetric(0, "ns/op")
					b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "ns/http-request")
					b.ReportMetric(float64(bodyBytes)/float64(b.N), "body-bytes/request")
					b.ReportMetric(float64(n*nativePoints), "values/request")
				})
			}
		}
	}
}
