// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

const (
	promGauge   = "corpus.pressure"
	promCounter = "corpus.events_total"
	promEpoch   = fixture.T0 - fixture.T0%1800
	promSlots   = 6000
)

type promChild struct {
	name, id       string
	gauge, counter fixture.Chart
}

func seedPromChild(t testing.TB, n int, varied bool) promChild {
	t.Helper()
	c := promChild{name: fmt.Sprintf("promql-child-%d", n), id: guid(8500 + n)}
	noise := rand.New(rand.NewPCG(uint64(n), 8500))
	c.gauge = fixture.Series(promGauge, promGauge, promEpoch, promSlots, 1,
		func(i int) string {
			if varied {
				return strconv.Itoa(6 * (1 + noise.IntN(1024)))
			}
			return strconv.Itoa(6 * (i + n))
		},
		func(i int) string {
			if i >= 1023 && i <= 1026 {
				return stream.FlagEmpty
			}
			return stream.FlagNotAnomalous
		})
	c.counter = fixture.Series(promCounter, promCounter, promEpoch, promSlots, 1,
		func(i int) string {
			if varied {
				return strconv.Itoa(1 + noise.IntN(32))
			}
			if i < 1020 {
				return strconv.Itoa(2 * n)
			}
			return strconv.Itoa(4 * n)
		}, func(i int) string {
			if i == 1028 {
				return stream.FlagReset
			}
			return stream.FlagNotAnomalous
		})
	c.counter.Dimensions[0].Algorithm = "incremental"
	conn := connect(t, c.name, c.id, stream.CapsLive)
	conn.Linef("LABEL population 2 generated")
	conn.Linef("OVERWRITE")
	for _, chart := range []*fixture.Chart{&c.gauge, &c.counter} {
		chart.Labels = [][2]string{{"site", "test"}}
		chart.Define(conn)
		chart.PushLive(conn)
	}
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, chart := range []fixture.Chart{c.gauge, c.counter} {
		if _, err := td.WaitRetention(c.name, chart.Context, chart.FirstT(), chart.LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

type promSample struct {
	time  int64
	value float64
}

type promExpected struct {
	labels  map[string]any
	samples []promSample
}

// Class A window arithmetic uses the submitted samples. The Netdata input is
// Class B: this branch @ 1cf8b45d7d62cbc02b0abdf27b1a10d08d4cbbbc,
// src/web/api/promql/provider.c:274-281,
// 292-305 and 321-338, src/libnetdata/storage-point.h:46-66. Empty slots mark
// staleness. Each dense counter slot contributes its stored rate after any reset.
// In a W-second window, W samples span W-1 seconds. The left extrapolation
// is one second and the right is zero, including after the specified reset.
func promExpectedValue(op string, dim fixture.Dimension, i, window int) (float64, bool) {
	read := func(j int) (float64, bool) {
		value, present := dim.Points[j-1].CollectedValue(dim.ID)
		return fixture.SNRoundTrip(value), present
	}
	switch op {
	case "selector", "host-scope", "identity", "alias-match":
		return read(i)
	case "irate":
		// In this resettable 1 Hz fixture the final stored increment is the instantaneous rate.
		return read(i)
	case "idelta":
		var latest float64
		haveLatest := false
		for j := i; j > i-window; j-- {
			if x, present := read(j); present {
				if haveLatest {
					return latest - x, true
				}
				latest, haveLatest = x, true
			}
		}
		return 0, false
	case "counter-level", "rate":
		var level, firstLevel float64
		var resetLevels []float64
		first := i - window + 1
		for j := 1; j <= i; j++ {
			previous := level
			if dim.Points[j-1].Flags == stream.FlagReset {
				level = 0
			}
			x, _ := read(j)
			level += x
			if j == first {
				firstLevel = level
			}
			if j > first && level < previous {
				resetLevels = append(resetLevels, previous)
			}
		}
		if op == "counter-level" {
			return level, true
		}
		// Prometheus subtracts the endpoint levels before adding resets in order.
		delta := level - firstLevel
		for _, previous := range resetLevels {
			delta += previous
		}
		factor := (float64(window) / float64(window-1)) / float64(window)
		return delta * factor, true
	case "last":
		for j := i; j > i-window; j-- {
			if x, present := read(j); present {
				return x, true
			}
		}
		return 0, false
	case "min", "max":
		var best float64
		found := false
		for j := i - window + 1; j <= i; j++ {
			if x, present := read(j); present && (!found || (op == "min" && x < best) || (op == "max" && x > best)) {
				best, found = x, true
			}
		}
		return best, found
	case "average", "count", "sum", "present", "stdvar", "stddev":
		sum, count, sumSquares := 0.0, 0.0, 0.0
		for j := i - window + 1; j <= i; j++ {
			if x, ok := read(j); ok {
				sum += x
				sumSquares += x * x
				count++
			}
		}
		if count == 0 {
			return 0, false
		}
		if op == "count" {
			return count, true
		}
		if op == "sum" {
			return sum, true
		}
		if op == "present" {
			return 1, true
		}
		if op == "stdvar" || op == "stddev" {
			// The submitted integers keep both moment products exactly representable.
			variance := (sumSquares*count - sum*sum) / (count * count)
			if op == "stddev" {
				return math.Sqrt(variance), true
			}
			return variance, true
		}
		return sum / count, true
	default:
		panic("unknown PromQL fixture operation: " + op)
	}
}

// The generated labels follow the Class B Netdata mapping on this branch
// @ 1cf8b45d7d62cbc02b0abdf27b1a10d08d4cbbbc: src/plugins.d/pluginsd_parser.c:195-208,813-834,
// src/database/rrdset-index-id.c:23-27, src/web/api/promql/metadata.c:191-211,320-367.
func promLabels(c promChild, ch fixture.Chart, metricName string) map[string]any {
	dim := ch.Dimensions[0].ID
	labels := map[string]any{
		"netdata_chart_id": ch.ID, "netdata_chart_name": ch.ID, "netdata_context": ch.Context,
		"netdata_dimension_id": dim, "netdata_dimension_name": dim, "netdata_units": ch.Units,
		"netdata_host_name": c.name, "netdata_host_id": c.id,
		"netdata_host_label_population": "generated", "netdata_host_label__os": "linux",
		"netdata_host_label__hostname": c.name, "netdata_host_label__is_ephemeral": "false",
		"_collect_plugin": "fixture-pusher", "_collect_module": "corpus", "site": "test",
	}
	if metricName != "" {
		labels["__name__"] = metricName
	}
	return labels
}

func checkPromRows(t testing.TB, doc map[string]any, kind string, wanted map[string]promExpected, identity bool) {
	t.Helper()
	checkPromRowsBy(t, doc, kind, wanted, identity, func(labels map[string]any) string {
		host, _ := labels["netdata_host_name"].(string)
		return host
	})
}

func checkPromRowsBy(t testing.TB, doc map[string]any, kind string, wanted map[string]promExpected, identity bool, seriesID func(map[string]any) string) {
	t.Helper()
	data, ok := doc["data"].(map[string]any)
	if doc["status"] != "success" || !ok || data["resultType"] != kind ||
		doc["warnings"] != nil || doc["infos"] != nil {
		t.Fatalf("unexpected PromQL envelope for %s: %+v", kind, doc)
	}
	rows, ok := data["result"].([]any)
	if !ok || len(rows) != len(wanted) {
		t.Fatalf("result has %d series, want %d: %v", len(rows), len(wanted), data)
	}
	seen := map[string]bool{}
	for _, raw := range rows {
		row, ok := raw.(map[string]any)
		if !ok || len(row) != 2 {
			t.Fatalf("invalid result row: %v", raw)
		}
		labels, ok := row["metric"].(map[string]any)
		id := seriesID(labels)
		want, exists := wanted[id]
		if !ok || !exists || seen[id] || labels["__name__"] != want.labels["__name__"] {
			t.Fatalf("unexpected or duplicate series %q with name %v", id, labels["__name__"])
		}
		if identity && !reflect.DeepEqual(labels, want.labels) {
			t.Fatalf("unexpected or duplicate series labels: got %v, want %v", labels, want.labels)
		}
		seen[id] = true
		if identity {
			continue
		}
		values, ok := row["values"].([]any)
		if kind == "vector" {
			values, ok = []any{row["value"]}, row["value"] != nil
		}
		if !ok || len(values) != len(want.samples) {
			t.Fatalf("%s: got %v, want %v", id, values, want.samples)
		}
		for i, rawPoint := range values {
			pair, ok := rawPoint.([]any)
			if !ok || len(pair) != 2 {
				t.Fatalf("invalid sample %v", rawPoint)
			}
			stamp, stampOK := pair[0].(float64)
			str, strOK := pair[1].(string)
			value, err := strconv.ParseFloat(str, 64)
			w := want.samples[i]
			if !stampOK || !strOK || err != nil || stamp != float64(w.time) || math.Float64bits(value) != math.Float64bits(w.value) {
				t.Fatalf("%s sample %d: got %v, want [%d, %v]", id, i, pair, w.time, w.value)
			}
		}
	}
}

// These expectations use the generated base samples. An automatic-tier trial can choose a different input.
func promFineQuery(host string, ranged bool, params url.Values) (map[string]any, error) {
	if *promRequireAutoTiers {
		params.Set("tier", "0")
	}
	return td.PromQL(host, ranged, params)
}

// Move the evaluation and its storage offset together to send identical windows through the generic path.
func checkShiftedRange(t testing.TB, scope, expression string, first, end, step int, direct map[string]any, wantForward float64) {
	t.Helper()
	if strings.HasSuffix(expression, "])") {
		expression = strings.TrimSuffix(expression, ")") + " offset 1s)"
	} else {
		expression += " offset 1s"
	}
	params := url.Values{"query": {expression}, "start": {strconv.Itoa(promEpoch + first + 1)},
		"end": {strconv.Itoa(promEpoch + end + 1)}, "step": {strconv.Itoa(step)}, "stats": {"all"}}
	shifted, err := promFineQuery(scope, true, params)
	if err != nil || shifted["status"] != "success" {
		t.Fatalf("shifted query failed: %v, %v", err, shifted["error"])
	}
	forwardData := direct["data"].(map[string]any)
	shiftedData := shifted["data"].(map[string]any)
	for _, raw := range shiftedData["result"].([]any) {
		for _, rawPoint := range raw.(map[string]any)["values"].([]any) {
			point := rawPoint.([]any)
			point[0] = point[0].(float64) - 1
		}
	}
	stats := func(data map[string]any) (any, any) {
		view := data["stats"].(map[string]any)
		selection := view["netdata"].(map[string]any)["selection"].(map[string]any)
		return selection["forwardSelectors"], view["samples"].(map[string]any)["totalQueryableSamples"]
	}
	fPath, fCount := stats(forwardData)
	gPath, gCount := stats(shiftedData)
	if fPath != wantForward || gPath != float64(0) || fCount != gCount ||
		!reflect.DeepEqual(forwardData["result"], shiftedData["result"]) ||
		!reflect.DeepEqual(direct["warnings"], shifted["warnings"]) || !reflect.DeepEqual(direct["infos"], shifted["infos"]) {
		t.Fatalf("forward/generic mismatch in %q on [%d,%d] step %d: paths %v/%v, logical samples %v/%v",
			expression, first, end, step, fPath, gPath, fCount, gCount)
	}
}

func TestPromQLGeneratedCorpus(t *testing.T) {
	gauge := `{__name__="` + promGauge + `"}`
	counter := `{__name__="` + promCounter + `"}`
	cases := []struct {
		op, expression string
		window         int
	}{
		{"selector", gauge, 0}, {"average", "avg_over_time(" + gauge + "[%ds])", 4},
		{"count", "count_over_time(" + gauge + "[%ds])", 4},
		{"sum", "sum_over_time(" + gauge + "[%ds])", 4},
		{"present", "present_over_time(" + gauge + "[%ds])", 4},
		{"stdvar", "stdvar_over_time(" + gauge + "[%ds])", 4},
		{"stddev", "stddev_over_time(" + gauge + "[%ds])", 4},
		{"min", "min_over_time(" + gauge + "[%ds])", 4},
		{"max", "max_over_time(" + gauge + "[%ds])", 4},
		{"last", "last_over_time(" + gauge + "[%ds])", 4},
		{"idelta", "idelta(" + gauge + "[%ds])", 4},
		{"rate", "rate(" + counter + "[%ds])", 5}, {"irate", "irate(" + counter + "[%ds])", 5}, {"counter-level", counter, 0},
		{"host-scope", gauge, 0},
		{"identity", gauge, 0},
		{"alias-match", `corpus_pressure{netdata_host_name=~"promql-child-[2]",netdata_dimension_id="load"}`, 0},
	}
	for _, tc := range cases {
		registerContract(t, "PromQL/"+tc.op)
	}
	registerContract(t, "PromQL/forced-tier")
	if *promTierAudit {
		t.Run("tier-input-precision", checkPromTierInputPrecision)
		t.Run("tier-count", checkPromTierCounts)
		t.Run("tier-rate-ambiguity", checkPromTierRateAmbiguity)
		t.Run("tier-count-restart", checkPromTierCountRestart)
		t.Run("tier-horizon", checkPromTierHorizon)
		t.Run("tier-page-gap", checkPromTierPageGap)
		t.Run("tier-counter-boundary", checkPromCounterBoundaryStates)
		if *promRequireAutoTiers {
			t.Run("tier-automatic-roles", checkPromAutomaticRoles)
			t.Run("tier-cadence-change", checkPromHistoricalCadence)
			t.Run("tier-single-record", checkPromStoredSingleton)
			t.Run("tier-selector-lookback", checkPromSelectorLookback)
			t.Run("tier-retained-selector-age", checkPromRetainedSelectorAge)
		}
	}
	children := []promChild{seedPromChild(t, 1, false), seedPromChild(t, 2, false)}
	if *promRetainedMedian {
		if os.Getenv("PROMQL_QUALIFICATION_STREAMING") == "1" {
			t.Run("streaming-median", func(t *testing.T) { checkRetainedMedian(t, children, true) })
		} else {
			t.Run("retained-median", func(t *testing.T) { checkRetainedMedian(t, children, false) })
		}
	}
	t.Run("forced-tier", func(t *testing.T) {
		trackContract(t, "PromQL/forced-tier")
		checkPromForcedTier(t, children)
	})
	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			trackContract(t, "PromQL/"+tc.op)
			scope := ""
			if tc.op == "host-scope" {
				scope = children[1].name
			}
			// Dense samples at both edges of the gap and reset, then a longer sparse grid.
			type grid struct{ first, last, step, window int }
			grids := []grid{{1018, 1034, 1, tc.window}, {64, 1984, 60, tc.window},
				{1024, 1024, 0, tc.window}, {1030, 1030, 0, tc.window}}
			const fixedStart, fixedEnd = 1740, 2340
			forward := tc.window > 0 || tc.op == "selector"
			if *promRequireForward && forward {
				for _, step := range []int{60, 30} {
					grids = append(grids, grid{fixedStart, fixedEnd, step, 301})
				}
			}
			if tc.op == "identity" {
				grids = []grid{{1030, 1030, 0, 0}}
			}
			if tc.op == "average" || tc.op == "rate" {
				for _, step := range []int{30, 60, 300, 1800} {
					first := (max(1020, step+1) + step - 1) / step * step
					grids = append(grids, grid{first, first + step, step, step + 1})
				}
			}
			if tc.op == "count" {
				grids = append(grids, grid{1200, 1800, 300, 300})
			}
			var firstGridPages float64
			for _, g := range grids {
				start, end, step := g.first, g.last, g.step
				expr := tc.expression
				if tc.window != 0 {
					expr = fmt.Sprintf(tc.expression, g.window)
				}
				params := url.Values{"query": {expr}}
				kind := "matrix"
				if step == 0 {
					kind, step = "vector", 1
					params.Set("time", strconv.Itoa(promEpoch+start))
				} else {
					params.Set("start", strconv.Itoa(promEpoch+start))
					params.Set("end", strconv.Itoa(promEpoch+end))
					params.Set("step", strconv.Itoa(step))
				}
				want := map[string]promExpected{}
				for _, c := range children {
					if (scope != "" && scope != c.name) || (tc.op == "alias-match" && c.name != children[1].name) {
						continue
					}
					ch := c.gauge
					if tc.op == "rate" || tc.op == "irate" || tc.op == "counter-level" {
						ch = c.counter
					}
					name := ""
					if tc.window == 0 || tc.op == "last" {
						name = ch.Context
					}
					if tc.op == "alias-match" {
						name = "corpus_pressure"
					}
					row := promExpected{labels: promLabels(c, ch, name)}
					for i := start; i <= end; i += step {
						if x, present := promExpectedValue(tc.op, ch.Dimensions[0], i, g.window); present {
							row.samples = append(row.samples, promSample{int64(promEpoch + i), x})
						}
					}
					if len(row.samples) > 0 {
						want[c.name] = row
					}
				}
				compare := *promRequireForward && kind == "matrix" && (forward || tc.op == "counter-level")
				if compare {
					params.Set("stats", "all")
				}
				doc, err := promFineQuery(scope, kind == "matrix", params)
				if err != nil {
					t.Fatal(err)
				}
				checkPromRows(t, doc, kind, want, tc.op == "identity")
				if tc.op == "last" && start == 1018 {
					params.Set("query", `last_over_time(corpus_pressure{netdata_dimension_id="load"}[4s])`)
					alias, err := promFineQuery(scope, true, params)
					if err != nil {
						t.Fatal(err)
					}
					for _, row := range want {
						row.labels["__name__"] = "corpus_pressure"
					}
					checkPromRows(t, alias, kind, want, true)
					checkPromRows(t, alias, kind, want, false)
				}
				if compare {
					checkShiftedRange(t, scope, expr, start, end, step, doc, 1)
					if tc.op == "last" && start == 1018 {
						stats := doc["data"].(map[string]any)["stats"].(map[string]any)
						total := stats["samples"].(map[string]any)["totalQueryableSamples"]
						read := stats["netdata"].(map[string]any)["samplesRead"]
						// Per child, 17 four-slot windows span 20 input slots with a four-slot gap.
						if total != float64(104) || read != float64(32) {
							t.Fatalf("last counted %v window members and %v distinct inputs, want 104 and 32", total, read)
						}
					}
					if start == fixedStart && end == fixedEnd {
						window := g.window
						if tc.op == "selector" {
							window = 300 // Default lookback.
						}
						wantPositions := len(children) * (end - start + window)
						stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
						if stats["samplesFetched"] != float64(wantPositions) {
							t.Fatalf("%s with step %d fetched %v positions in the same input interval, want %d", tc.op, step, stats["samplesFetched"], wantPositions)
						}
						if tc.op == "min" || tc.op == "max" || tc.op == "last" || tc.op == "irate" || tc.op == "idelta" {
							selection := stats["selection"].(map[string]any)
							pages := selection["acquiredPages"].(float64)
							if pages == 0 || (firstGridPages != 0 && pages != firstGridPages) || selection["pinnedReplayPoints"] != float64(0) {
								t.Fatalf("%s with step %d acquired %v pages (previous %v), replayed %v positions", tc.op, step, pages, firstGridPages, selection["pinnedReplayPoints"])
							}
							firstGridPages = pages
						}
					}
				}
			}
			if tc.op == "alias-match" {
				params := url.Values{"query": {`corpus_pressure{netdata_host_name=~"promql-child-[2]",netdata_dimension_id="missing"}`},
					"time": {strconv.Itoa(promEpoch + 1030)}}
				doc, err := td.PromQL("", false, params)
				if err != nil {
					t.Fatal(err)
				}
				checkPromRows(t, doc, "vector", nil, false)
			}
		})
	}
}

func checkRetainedMedian(t *testing.T, children []promChild, streaming bool) {
	t.Helper()
	query := func(scope, expression string, start, end, step, tier int) (map[string]any, map[string]any) {
		t.Helper()
		params := url.Values{"query": {expression}, "start": {strconv.Itoa(promEpoch + start)},
			"end": {strconv.Itoa(promEpoch + end)}, "step": {strconv.Itoa(step)}, "tier": {strconv.Itoa(tier)}, "stats": {"all"}}
		doc, err := td.PromQL(scope, true, params)
		if err != nil || doc["status"] != "success" {
			t.Fatalf("median request failed: %v, %v", err, doc["error"])
		}
		stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
		return doc, stats["selection"].(map[string]any)
	}
	for _, tc := range []struct{ name, scope string }{{"one", children[0].name}, {"fleet", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			scope := tc.scope
			var unionPages float64
			type grid struct{ first, last, step, width int }
			grids := []grid{
				{1018, 1034, 1, 4}, {2100, 2400, 60, 1201}, {1740, 2340, 60, 301}, {1740, 2340, 30, 301},
			}
			if streaming {
				grids = append(grids, grid{-2, 12, 1, 4}, grid{900, 1200, 60, 60})
			}
			for _, grid := range grids {
				expr := fmt.Sprintf(`quantile_over_time(0.5,{__name__=%q}[%ds])`, promGauge, grid.width)
				doc, sel := query(scope, expr, grid.first, grid.last, grid.step, 0)
				want := map[string]promExpected{}
				var memberships, distinct int
				for _, child := range children {
					if scope != "" && child.name != scope {
						continue
					}
					dim := child.gauge.Dimensions[0]
					row := promExpected{labels: promLabels(child, child.gauge, "")}
					seen := map[int]bool{}
					for end := grid.first; end <= grid.last; end += grid.step {
						var values []float64
						for j := max(1, end-grid.width+1); j <= min(end, len(dim.Points)); j++ {
							if v, present := dim.Points[j-1].CollectedValue(dim.ID); present {
								values = append(values, fixture.SNRoundTrip(v))
								seen[j] = true
							}
						}
						if n := len(values); n != 0 {
							memberships += n
							slices.Sort(values)
							row.samples = append(row.samples, promSample{int64(promEpoch + end), (values[(n-1)/2] + values[n/2]) / 2})
						}
					}
					distinct += len(seen)
					want[child.name] = row
				}
				checkPromRows(t, doc, "matrix", want, true)
				checkPromRows(t, doc, "matrix", want, false)
				if !streaming {
					checkShiftedRange(t, scope, expr, grid.first, grid.last, grid.step, doc, 1)
				}
				stats := doc["data"].(map[string]any)["stats"].(map[string]any)
				if stats["samples"].(map[string]any)["totalQueryableSamples"] != float64(memberships) ||
					stats["netdata"].(map[string]any)["samplesRead"] != float64(distinct) ||
					sel["readersOpened"] != float64(len(want)) || sel["cursorsOpened"] != float64(len(want)) ||
					sel["maxOpenWindows"] != float64(1) || sel["pinnedReplayPoints"].(float64) <= 0 {
					t.Fatalf("median scope %q grid %+v: want %d members, %d memberships and %d distinct inputs, got %v", scope, grid, len(want), memberships, distinct, stats)
				}
				if grid.width == 301 {
					pages := sel["acquiredPages"].(float64)
					if pages == 0 || (unionPages != 0 && pages != unionPages) {
						t.Fatalf("halving step changed acquired pages: %.0f → %.0f", unionPages, pages)
					}
					unionPages = pages
				}
			}
		})
	}
	if streaming {
		return // The frozen evaluator uses a whole-roster decision for its optional retained median.
	}
	// Both algorithms must match the same exact selector to exercise whole-roster admission.
	const mixed = "corpus.median_mixed"
	for i, algorithm := range []string{"absolute", "incremental"} {
		host, id := fmt.Sprintf("promql-median-mixed-%d", i), guid(8710+i)
		ch := fixture.Series(mixed, mixed, promEpoch, 300, 1, func(j int) string { return strconv.Itoa(j) }, func(int) string { return stream.FlagNotAnomalous })
		ch.Dimensions[0].Algorithm = algorithm
		pushLiveBurst(t, host, id, ch)
		if _, err := td.WaitStoredRetention(host, mixed, ch.FirstT(), ch.LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	mixedExpr := fmt.Sprintf(`quantile_over_time(0.5,{__name__=%q}[60s])`, mixed)
	mixedDoc, mixedSelection := query("", mixedExpr, 180, 240, 60, 0)
	if len(mixedDoc["data"].(map[string]any)["result"].([]any)) != 2 || mixedSelection["pinnedReplayPoints"] != float64(0) {
		t.Fatalf("mixed gauge and counter roster: %v", mixedDoc)
	}
	checkShiftedRange(t, "", mixedExpr, 180, 240, 60, mixedDoc, 0)
	child := children[0]
	for _, tc := range []struct {
		host, metric, quantile string
		tier                   int
	}{{child.name, promCounter, "0.5", 0},
		{child.name, promGauge, "0.25", 0}, {child.name, promGauge, "0.5", 1}} {
		expr := fmt.Sprintf(`quantile_over_time(%s,{__name__=%q}[180s])`, tc.quantile, tc.metric)
		_, sel := query(tc.host, expr, 1740, 1800, 60, tc.tier)
		if sel["pinnedReplayPoints"] != float64(0) || sel["forwardSelectors"] != float64(0) {
			t.Fatalf("unsupported selection used a retained window: %v, %v", tc, sel)
		}
	}
}

// Class B: this branch @ 1cf8b45d7d62cbc02b0abdf27b1a10d08d4cbbbc,
// src/database/rrddim-collection.c:130-168. Collection builds the minute sum from the input values.
func checkPromTierInputPrecision(t *testing.T) {
	const host, metric = "promql-precision", "corpus.precision_total"
	const section = 1800
	id := guid(8550)
	ch := fixture.Series(metric, metric, promEpoch, 2*section, 1, func(i int) string {
		if i > section {
			return "0.00000004"
		}
		if i%2 == 0 {
			return "0.00000144"
		}
		return "0.00000124"
	}, notAnom)
	ch.Dimensions[0].Algorithm = "incremental"
	pushLiveBurst(t, host, id, ch)
	if _, err := td.WaitStoredRetention(host, metric, ch.FirstT(), ch.LastT(), 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := td.Restart(); err != nil {
		t.Fatal(err)
	}
	if _, err := td.WaitStoredRetention(host, metric, ch.FirstT(), ch.LastT(), 30*time.Second); err != nil {
		t.Fatal(err)
	}
	const step = 300
	factor := (float64(step+1) / step) / (step + 1)
	for _, tc := range []struct {
		name        string
		offset      int
		left, right float64
	}{
		{"rounded-positive", 0, 1.24e-6, 1.44e-6},
		{"rounded-to-zero", section, 4e-8, 4e-8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			first := promEpoch + tc.offset + 900
			end := first + step
			doc, err := promFineQuery(host, true, url.Values{"query": {`rate({__name__="corpus.precision_total"}[301s])`},
				"start": {strconv.Itoa(first)}, "end": {strconv.Itoa(end)}, "step": {"300"}})
			if err != nil {
				t.Fatal(err)
			}
			var row promExpected
			for at := first; at <= end; at += step {
				v, _ := promExpectedValue("rate", ch.Dimensions[0], at-promEpoch, step+1)
				row.samples = append(row.samples, promSample{int64(at), v})
			}
			checkPromRows(t, doc, "matrix", map[string]promExpected{host: row}, false)

			fine := (fixture.SNRoundTrip(tc.left) + fixture.SNRoundTrip(tc.right)) / 2
			minute := (tc.left + tc.right) / 2
			for tier, expected := range []float64{fine, minute} {
				col, reads := storedCounterSums(t, host, id, metric, tier, int64(first-step), int64(end), 2)
				for i, point := range col {
					if point.T != int64(first+i*step) || point.Value == nil {
						t.Fatalf("missing or off-grid precision control on tier %d at row %d", tier, i)
					}
					got := *point.Value * factor
					if math.IsNaN(got) || math.Abs(got-expected) > 1e-12 || (got == 0) != (expected == 0) {
						t.Fatalf("tier %d at %d gives %.17g from %d reads, want %.17g within 1e-12 with identical zero status", tier, point.T, got, reads, expected)
					}
					t.Logf("%s tier %d gives %.17g", tc.name, tier, got)
				}
			}
		})
	}
}
