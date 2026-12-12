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
	nativeEnd    = promEpoch + promHistoryEnd
)

func nativeBaselineSpacing(shape string) (step, window int) {
	if shape == "idelta" {
		return 1, 2
	}
	return nativeBucket, nativeBucket
}

func nativeBaselineQuery(engine, shape string, hosts, ids []string, points, end int) (string, url.Values) {
	step, width := nativeBaselineSpacing(shape)
	after := end - step*points + 1
	metric := promGauge
	if shape == "irate" {
		metric = promCounter
	}
	if engine == "native" {
		method := shape
		if shape == "last" || shape == "irate" {
			method = "latest"
		}
		if shape == "idelta" {
			// Native incremental_sum seeds its first difference from the preceding gauge.
			method = "incremental_sum"
			after--
			points++
		}
		return "/api/v2/data", url.Values{
			"scope_nodes": {strings.Join(ids, "|")}, "scope_contexts": {metric}, "dimensions": {"load"},
			"group_by": {"node,dimension"}, "aggregation": {"avg"}, "time_group": {method},
			"after": {strconv.Itoa(after)}, "before": {strconv.Itoa(end)}, "points": {strconv.Itoa(points)},
			"tier": {"0"}, "options": {"unaligned,virtual-points,flip,jsonwrap,minify"}, "format": {"json"}, "timeout": {"25000"},
		}
	}
	match := "=~"
	if len(hosts) == 1 {
		match = "="
	}
	window := fmt.Sprintf(`{__name__=%q,netdata_host_name%s%q,netdata_dimension_id="load"}[%ds]`,
		metric, match, strings.Join(hosts, "|"), width)
	expr := shape + "_over_time(" + window + ")"
	switch shape {
	case "average":
		expr = "avg_over_time(" + window + ")"
	case "irate", "idelta":
		expr = shape + "(" + window + ")"
	case "median":
		expr = "quantile_over_time(0.5," + window + ")"
	}
	return "/api/v1/query_range", url.Values{
		"query": {expr}, "start": {strconv.Itoa(after + step - 1)}, "end": {strconv.Itoa(end)},
		"step": {strconv.Itoa(step)}, "tier": {"0"}, "timeout": {"25s"},
	}
}

func nativeBaselineRows(hosts []string, shape string, points, last int) map[string]promExpected {
	want := make(map[string]promExpected, len(hosts))
	step, _ := nativeBaselineSpacing(shape)
	for child, host := range hosts {
		var row promExpected
		if shape == "last" {
			row.labels = map[string]any{"__name__": promGauge}
		}
		for end := last - (points-1)*step; end <= last; end += step {
			if shape == "idelta" {
				slot := end - promEpoch
				diff := promHistoryValue(child+1, slot, false) - promHistoryValue(child+1, slot-1, false)
				row.samples = append(row.samples, promSample{time: int64(end), value: float64(diff)})
				continue
			}
			var total int64
			var values [nativeBucket]int
			for i := range values {
				values[i] = promHistoryValue(child+1, end-promEpoch-nativeBucket+1+i, shape == "irate")
				total += int64(values[i])
			}
			value := float64(total)
			switch shape {
			case "average":
				value /= nativeBucket
			case "median":
				slices.Sort(values[:])
				value = float64(values[nativeBucket/2-1]+values[nativeBucket/2]) / 2
			case "min":
				value = float64(slices.Min(values[:]))
			case "max":
				value = float64(slices.Max(values[:]))
			case "last", "irate":
				value = float64(values[nativeBucket-1])
			}
			row.samples = append(row.samples, promSample{time: int64(end), value: value})
		}
		want[host] = row
	}
	return want
}

func checkNativeBaselineRows(b *testing.B, doc map[string]any, shape string, hosts, ids []string, want map[string]promExpected) {
	b.Helper()
	view := doc["view"].(map[string]any)
	columns := view["dimensions"].(map[string]any)["ids"].([]any)
	result := doc["result"].(map[string]any)
	labels, rows := result["labels"].([]any), result["data"].([]any)
	samples := want[hosts[0]].samples
	points := len(samples)
	end := int(samples[points-1].time)
	step, _ := nativeBaselineSpacing(shape)
	after := end - step*points + 1
	if shape == "idelta" {
		after--
		if len(rows) == 0 {
			b.Fatal("missing native incremental_sum initialization row")
		}
		first := rows[0].([]any)
		if len(first) != len(labels) || first[0] != float64(after) || slices.ContainsFunc(first[1:], func(v any) bool { return v != nil }) {
			b.Fatal("native incremental_sum did not start with one empty initialization row")
		}
		rows = rows[1:]
	}
	if view["update_every"] != float64(step) || view["after"] != float64(after) || view["before"] != float64(end) ||
		len(columns) != len(hosts) || len(labels) != len(hosts)+1 || labels[0] != "time" || len(rows) != points {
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
	for _, workload := range []struct {
		shape  string
		points int
	}{{"average", 360}, {"sum", 360}, {"min", 360}, {"max", 360}, {"last", 360}, {"median", 60}, {"irate", 60}, {"idelta", 60}} {
		shape, points := workload.shape, workload.points
		end := nativeEnd
		if shape == "irate" {
			// The generator fixes every thirtieth counter increment. Sample the preceding second.
			end--
		}
		for _, n := range []int{1, len(hosts)} {
			want := nativeBaselineRows(hosts[:n], shape, points, end)
			for _, engine := range []string{"native", "promql"} {
				b.Run(fmt.Sprintf("%s/%d-series/%s", shape, n, engine), func(b *testing.B) {
					path, params := nativeBaselineQuery(engine, shape, hosts[:n], ids[:n], points, end)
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
							checkNativeBaselineRows(b, doc, shape, hosts[:n], ids[:n], want)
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
					b.ReportMetric(float64(n*points), "values/request")
				})
			}
		}
	}
}
