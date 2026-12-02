// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/canon"
	"github.com/netdata/netdata/tests/query-corpus/daemon"
	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

func benchmarkPromResponse(b *testing.B, req *http.Request, attempt string) (map[string]any, int, time.Duration) {
	b.Helper()
	doc, code, elapsed, _ := benchmarkQueryResponse(b, req, attempt)
	return doc, code, elapsed
}

func benchmarkQueryResponse(b *testing.B, req *http.Request, attempt string) (map[string]any, int, time.Duration, int) {
	b.Helper()
	start := time.Now()
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		b.Fatal(err)
	}
	raw, readErr := io.ReadAll(response.Body)
	elapsed := time.Since(start)
	err = response.Body.Close()
	if readErr != nil || err != nil {
		b.Fatalf("HTTP %d, read %v, close %v", response.StatusCode, readErr, err)
	}
	if os.Getenv("PROMQL_QUALIFICATION_FOOTPRINT") == "1" {
		id := response.Header.Get("X-Transaction-ID")
		if len(id) != 32 {
			b.Fatalf("missing X-Transaction-ID for HTTP %d", response.StatusCode)
		}
		deadline := req.URL.Query().Get("timeout")
		if deadline == "" {
			deadline = "default"
		}
		b.Logf("PROMQL_REQUEST %s %s %d %s %s", b.Name(), id, response.StatusCode, deadline, attempt)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		b.Fatal(err)
	}
	return doc, response.StatusCode, elapsed, len(raw)
}

func promBenchRequest(b *testing.B, shape string, hosts []string, first, end, step int, deadline string) *http.Request {
	b.Helper()
	name := promGauge
	if shape == "rate" {
		name = promCounter
	}
	expr := fmt.Sprintf(`{__name__=%q,netdata_host_name=~%q,netdata_dimension_id="load"}`, name, strings.Join(hosts, "|"))
	if shape == "rate" || shape == "average" {
		fun := "rate"
		if shape == "average" {
			fun = "avg_over_time"
		}
		expr = fmt.Sprintf("%s(%s[%ds])", fun, expr, step+1)
	}
	params := url.Values{"query": {expr}, "start": {strconv.Itoa(promEpoch + first)}, "end": {strconv.Itoa(promEpoch + end)}, "step": {strconv.Itoa(step)}}
	if deadline != "" {
		params.Set("timeout", deadline)
		params.Set("stats", "all")
	}
	req, err := http.NewRequestWithContext(b.Context(), http.MethodGet, td.BaseURL+"/api/v1/query_range?"+params.Encode(), nil)
	if err != nil {
		b.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "identity")
	return req
}

// Measure completed HTTP requests against persisted, deterministically varied
// values. Every response is checked outside its timed interval.
func BenchmarkPromQLGenerated(b *testing.B) {
	children := make([]promChild, 4)
	for i := range children {
		children[i] = seedPromChild(b, 21+i, true)
	}
	if err := td.Restart(); err != nil {
		b.Fatal(err)
	}
	for _, child := range children {
		for _, ch := range []string{promGauge, promCounter} {
			if _, err := td.WaitStoredRetention(child.name, ch, promEpoch+1, promEpoch+promSlots, 30*time.Second); err != nil {
				b.Fatal(err)
			}
		}
	}
	for _, shape := range []string{"selector", "rate", "average"} {
		for _, size := range []struct{ series, history int }{{1, 900}, {1, 1800}, {1, 3600}, {2, 900}, {4, 900}} {
			b.Run(fmt.Sprintf("%s/%d-series/%ds", shape, size.series, size.history), func(b *testing.B) {
				const end, step, window = 4800, 30, 31
				first := end - size.history
				hosts := make([]string, 0, size.series)
				want := make(map[string]promExpected, size.series)
				for _, c := range children[:size.series] {
					hosts = append(hosts, c.name)
					ch := c.gauge
					if shape == "rate" {
						ch = c.counter
					}
					name := ""
					if shape == "selector" {
						name = ch.Context
					}
					row := promExpected{labels: promLabels(c, ch, name)}
					for at := first; at <= end; at += step {
						value, present := promExpectedValue(shape, ch.Dimensions[0], at, window)
						if !present {
							b.Fatalf("fixture missing slot %d", at)
						}
						row.samples = append(row.samples, promSample{int64(promEpoch + at), value})
					}
					want[c.name] = row
				}
				req := promBenchRequest(b, shape, hosts, first, end, step, "")
				var elapsed time.Duration
				timings := make([]time.Duration, 0, b.N)
				for i := 0; i <= b.N; i++ {
					attempt := "timed"
					if i == 0 {
						attempt = "warmup"
					}
					value, code, took := benchmarkPromResponse(b, req, attempt)
					if code != http.StatusOK {
						b.Fatalf("HTTP %d: %v", code, value["error"])
					}
					checkPromRows(b, value, "matrix", want, false)
					if i != 0 {
						timings = append(timings, took)
						elapsed += took
					}
				}
				if *promRequireForward {
					probe := promBenchRequest(b, shape, hosts, first, end, step, "25s")
					doc, code, _ := benchmarkPromResponse(b, probe, "work")
					if code != http.StatusOK {
						b.Fatalf("work probe HTTP %d: %v", code, doc["error"])
					}
					checkPromRows(b, doc, "matrix", want, false)
					stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
					checkForwardWork(b, stats, shape, len(hosts), size.history, step)
				}
				slices.Sort(timings)
				b.ReportMetric(0, "ns/op")
				b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "mean-ns/http")
				b.ReportMetric(float64(timings[(95*b.N-1)/100].Nanoseconds()), "p95-ns/http")
				b.ReportMetric(float64(size.series*(size.history/step+1)), "points/http")
			})
		}
	}
	if *promRequireForward {
		checkNoisyGaugeRate(b, children[0])
	}
}

// A decreasing gauge exercises the chronological corrections that ordinary monotonic counters do not retain.
func checkNoisyGaugeRate(b *testing.B, child promChild) {
	b.Helper()
	const end, width = 4800, 300
	dimension := child.gauge.Dimensions[0]
	var previous float64
	drops := 0
	for i := end - width + 1; i <= end; i++ {
		v, present := dimension.Points[i-1].CollectedValue(dimension.ID)
		if !present {
			b.Fatalf("missing generated point %d", i)
		}
		v = fixture.SNRoundTrip(v)
		if i > end-width+1 && v < previous {
			drops++
		}
		previous = v
	}
	expr := fmt.Sprintf(`rate({__name__=%q}[%ds])`, promGauge, width)
	timestamp := strconv.Itoa(promEpoch + end)
	doc, err := td.PromQL(child.name, true, url.Values{"query": {expr}, "start": {timestamp},
		"end": {timestamp}, "step": {"1"}, "stats": {"all"}})
	if err != nil || doc["status"] != "success" {
		b.Fatalf("gauge rate: %v, %v", err, doc["error"])
	}
	s := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)["selection"].(map[string]any)
	if drops == 0 || s["maxOpenWindows"] != float64(1) || s["maxResetEvents"] != float64(drops) {
		b.Fatalf("gauge rate held %v windows and %v resets, want one window and %d resets", s["maxOpenWindows"], s["maxResetEvents"], drops)
	}
	checkShiftedRange(b, child.name, expr, end, end, 1, doc)
	b.Logf("single %d-second gauge rate window retained %d chronological reset corrections", width, drops)
}

// These positive integer values fit the unscaled storage-number mantissa. All
// seven days of counter increments also sum exactly in binary64.
func promHistoryValue(child, slot int, counter bool) int {
	seed := uint64(child) << 1
	if counter {
		seed++
		// Each grid's first included counter increment covers at least one
		// average interval even if this is the first reconstructed level.
		if slot%30 == 0 {
			return (1 << 21) + 65535
		}
	}
	rng := rand.NewPCG(seed, uint64(slot))
	return (1 << 21) + int(rng.Uint64()&65535)
}

const (
	promHistoryEnd      = 7*86400 + 2*3600
	promHistorySlots    = promHistoryEnd + 3600
	promHistoryChildren = 20
)

var promHistoryFrom = flag.String("promql.history-from", "", "restore a completed generated history run for a benchmark comparison")
var promInterleaved = flag.Bool("promql.interleaved", false, "collect the stored-history series together at every timestamp")
var promRequireForward = flag.Bool("promql.require-forward", false, "require one native forward range reader per matched series and exact delivery work")
var promRetainedMedian = flag.Bool("promql.retained-median", false, "qualify single-gauge median replay over retained DBengine pages")
var promHistoryReference = flag.Bool("promql.history-reference", false, "start the stored-history benchmark with the extended correctness deadline")
var promTierAudit = flag.Bool("promql.tier-audit", false, "compare fine PromQL counts and rates with stored minute counter records")
var promRequireAutoTiers = flag.Bool("promql.require-auto-tiers", false, "also require automatic native tier selection in the tier audit")

const promHistoryMarker = "promql-history-v1"

var promHistoryGenerated, promWideGenerated bool

func storedHistoryMarker() string {
	if *promInterleaved {
		return "promql-interleaved-history-v1"
	}
	return promHistoryMarker
}

func restorePromHistory(runDir string) error {
	root, _, _ := strings.Cut(flag.Lookup("test.bench").Value.String(), "/")
	markerName := map[string]string{
		"^BenchmarkPromQLStoredHistory$":  storedHistoryMarker(),
		"^BenchmarkPromQLNativeBaseline$": storedHistoryMarker(),
		"^BenchmarkPromQLWideCatalogue$":  promWideStorageMarker(),
	}[root]
	if markerName == "" || flag.Lookup("test.run").Value.String() != "^$" {
		return fmt.Errorf("-promql.history-from requires one generated storage benchmark alone")
	}
	marker, err := os.ReadFile(filepath.Join(*promHistoryFrom, markerName))
	if err != nil || string(marker) != "complete\n" {
		return fmt.Errorf("missing completed generated history marker in %q", *promHistoryFrom)
	}
	// Only stored metrics and their catalogue belong to a replay. Daemon
	// configuration, process identity and credentials are created afresh.
	return os.CopyFS(filepath.Join(runDir, "cache"), os.DirFS(filepath.Join(*promHistoryFrom, "cache")))
}

func definePromHistoryChart(conn *stream.Conn, metric string) {
	algorithm := "absolute"
	if metric == promCounter {
		algorithm = "incremental"
	}
	conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Generated history", Family: "fixture", Units: "units", UpdateEvery: 1})
	conn.Dimension("load", algorithm, 1, 1)
}

func seedPromHistory(b *testing.B, child int, name, id string) {
	b.Helper()
	conn := connect(b, name, id, stream.CapsLive)
	for _, metric := range []string{promGauge, promCounter} {
		counter := metric == promCounter
		definePromHistoryChart(conn, metric)
		for i := 1; i <= promHistorySlots; i++ {
			conn.Begin2(metric, 1, int64(promEpoch+i))
			conn.Set2("load", strconv.Itoa(promHistoryValue(child, i, counter)), stream.FlagNotAnomalous)
			conn.End2()
		}
		if err := conn.Flush(); err != nil {
			b.Fatal(err)
		}
		if _, err := td.WaitStoredRetention(name, metric, promEpoch+1, promEpoch+promHistorySlots, 60*time.Second); err != nil {
			b.Fatal(err)
		}
	}
}

// The 20 children collect 120 metrics per timestamp. An extent holds up to 109 pages
// (MAX_PAGES_PER_EXTENT in src/database/engine/rrdengine.h).
func seedInterleavedPromHistory(b *testing.B, hosts, ids []string) {
	b.Helper()
	peers := [...]string{"peer_a", "peer_b", "peer_c", "peer_d"}
	conns := make([]*stream.Conn, len(hosts))
	for i, host := range hosts {
		conn := connect(b, host, ids[i], stream.CapsLive)
		definePromHistoryChart(conn, promGauge)
		for _, peer := range peers {
			conn.Dimension(peer, "absolute", 1, 1)
		}
		definePromHistoryChart(conn, promCounter)
		conns[i] = conn
	}
	for slot := 1; slot <= promHistorySlots; slot++ {
		at := int64(promEpoch + slot)
		for i, conn := range conns {
			conn.Begin2(promGauge, 1, at)
			conn.Set2("load", strconv.Itoa(promHistoryValue(i+1, slot, false)), stream.FlagNotAnomalous)
			for j, peer := range peers {
				seed := len(hosts) + i*len(peers) + j + 1
				conn.Set2(peer, strconv.Itoa(promHistoryValue(seed, slot, false)), stream.FlagNotAnomalous)
			}
			conn.End2()
			conn.Begin2(promCounter, 1, at)
			conn.Set2("load", strconv.Itoa(promHistoryValue(i+1, slot, true)), stream.FlagNotAnomalous)
			conn.End2()
		}
	}
	for i, conn := range conns {
		if err := conn.Flush(); err != nil {
			b.Fatal(err)
		}
		for _, metric := range []string{promGauge, promCounter} {
			if _, err := td.WaitStoredRetention(hosts[i], metric, promEpoch+1, promEpoch+promHistorySlots, 60*time.Second); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func promHistoryRows(shape string, hosts []string, first, step int) map[string]promExpected {
	want := make(map[string]promExpected, len(hosts))
	for child, host := range hosts {
		row := promExpected{labels: map[string]any{}}
		if shape == "selector" {
			row.labels["__name__"] = promGauge
		}
		for at := first; at <= promHistoryEnd; at += step {
			value := float64(promHistoryValue(child+1, at, false))
			if shape != "selector" {
				var sum int64
				start := at - step
				if shape == "rate" {
					start++ // The endpoint difference excludes the first increment.
				}
				for i := start; i <= at; i++ {
					sum += int64(promHistoryValue(child+1, i, shape == "rate"))
				}
				if shape == "rate" {
					window := float64(step + 1)
					value = float64(sum) * ((window / float64(step)) / window)
				} else {
					value = float64(sum) / float64(step+1)
				}
			}
			row.samples = append(row.samples, promSample{int64(promEpoch + at), value})
		}
		want[host] = row
	}
	return want
}

func waitPromHistoryTiers(b *testing.B, host, id, metric string) {
	b.Helper()
	const until = promEpoch + promHistoryEnd
	const firstNeeded = until - 7*86400 - 1801
	params := daemon.DataParams(metric, until-1, until, 1)
	params.Set("scope_nodes", id)
	deadline := time.Now().Add(30 * time.Second)
	for {
		// Restored child catalogues can become queryable after the parent HTTP API.
		doc, err := td.DataV3(host, params)
		var tiers []daemon.Retention
		if err == nil {
			tiers = perTierRetention(b, doc)
			if len(tiers) != 3 {
				b.Fatalf("%s %s has %d tiers", host, metric, len(tiers))
			}
			if !slices.ContainsFunc(tiers, func(span daemon.Retention) bool {
				return span.FirstEntry < 1 || span.FirstEntry > firstNeeded || span.LastEntry < until
			}) {
				return
			}
		}
		if time.Now().After(deadline) {
			b.Fatalf("%s %s did not publish seven-day retention on every tier: %+v, HTTP error: %v", host, metric, tiers, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// Run with -benchtime=1x. Keep original deadlines and qualify censored
// requests separately against the deterministic answer.
func checkForwardWork(b *testing.B, stats map[string]any, shape string, series, history, step int) {
	b.Helper()
	selection := stats["selection"].(map[string]any)
	window := step + 1
	if shape == "selector" {
		window = 300
	}
	steps := history/step + 1
	positions := history + window
	if step >= window {
		positions = steps * window
	}
	folds, windows := 0, 0
	if shape != "selector" {
		windows = (window + step - 1) / step
	}
	if shape == "average" {
		folds = series * steps * window
	}
	for key, want := range map[string]int{
		"forwardSelectors": 1, "cursorsOpened": series, "readersOpened": series,
		"foldUpdates": folds, "maxOpenWindows": windows, "pinnedReplayPoints": 0,
	} {
		if selection[key] != float64(want) {
			b.Fatalf("%s = %v, want %d", key, selection[key], want)
		}
	}
	for _, key := range []string{"acquiredPages", "mainCacheReferences", "codecPrefixPoints", "counterPrefixPoints",
		"pinnedReplayPoints", "foldUpdates", "maxOpenWindows", "maxResetEvents"} {
		value, ok := selection[key].(float64)
		if !ok {
			b.Fatalf("missing native reader counter %s", key)
		}
		b.ReportMetric(value, key+"/request")
	}
	if stats["samplesFetched"] != float64(series*positions) {
		b.Fatalf("fetched %v samples, want the %d positions in the window union", stats["samplesFetched"], series*positions)
	}
}

func preparePromHistory(b *testing.B) ([]string, []string) {
	b.Helper()
	var hosts, ids []string
	for i := 1; i <= promHistoryChildren; i++ {
		host, id := fmt.Sprintf("promql-history-%d", i), guid(8600+i)
		hosts, ids = append(hosts, host), append(ids, id)
		if *promHistoryFrom == "" && !*promInterleaved {
			seedPromHistory(b, i, host, id)
		}
	}
	if *promHistoryFrom == "" {
		if *promInterleaved {
			seedInterleavedPromHistory(b, hosts, ids)
		}
		if err := td.Restart(); err != nil {
			b.Fatal(err)
		}
		promHistoryGenerated = true
	}
	for i, host := range hosts {
		for _, metric := range []string{promGauge, promCounter} {
			waitPromHistoryTiers(b, host, ids[i], metric)
		}
	}
	return hosts, ids
}

func BenchmarkPromQLStoredHistory(b *testing.B) {
	hosts, ids := preparePromHistory(b)
	for _, grid := range []struct{ history, step int }{{900, 30}, {6 * 3600, 60}, {86400, 300}, {7 * 86400, 1800}} {
		for _, shape := range []string{"selector", "rate", "average"} {
			b.Run(fmt.Sprintf("%s/%d-series/%ds", shape, len(hosts), grid.history), func(b *testing.B) {
				first := promHistoryEnd - grid.history
				want := promHistoryRows(shape, hosts, first, grid.step)
				req := promBenchRequest(b, shape, hosts, first, promHistoryEnd, grid.step, "25s")
				extended := promBenchRequest(b, shape, hosts, first, promHistoryEnd, grid.step, "300s")
				firstAttempt := "timed"
				if *promHistoryReference {
					req = extended
					firstAttempt = "extended"
				}
				var elapsed time.Duration
				timings := make([]time.Duration, 0, b.N)
				var fetched, encounters float64
				timeouts := 0
				audit := *promTierAudit && shape == "rate" && grid.history >= 86400
				for i := 0; i < b.N; i++ {
					doc, code, took := benchmarkPromResponse(b, req, firstAttempt)
					elapsed += took
					timings = append(timings, took)
					if !*promHistoryReference && code == http.StatusServiceUnavailable && doc["errorType"] == "timeout" {
						timeouts++
						doc, code, _ = benchmarkPromResponse(b, extended, "extended")
					}
					if code != http.StatusOK {
						b.Fatalf("HTTP %d: %v", code, doc["error"])
					}
					checkPromRows(b, doc, "matrix", want, false)
					stats := doc["data"].(map[string]any)["stats"].(map[string]any)["netdata"].(map[string]any)
					if *promRequireForward {
						checkForwardWork(b, stats, shape, len(hosts), grid.history, grid.step)
					}
					fetched += stats["samplesFetched"].(float64)
					tiers := stats["storage"].(map[string]any)["tiers"].([]any)
					if audit && len(tiers) < queryCorpusStorageTiers {
						b.Fatalf("PromQL reported %d tier counters for %d configured tiers", len(tiers), queryCorpusStorageTiers)
					}
					for tier, raw := range tiers {
						observed := raw.(map[string]any)
						encounters += observed["pageEncounters"].(float64)
						if audit && (observed["points"].(float64) > 0) != (tier == 0) {
							b.Fatalf("fine PromQL reference used inconsistent tier %d: %v", tier, observed)
						}
					}
				}
				if audit {
					auditStoredRate(b, hosts, ids, first, grid.step, want)
				}
				b.ReportMetric(0, "ns/op")
				b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "mean-ns/timed-request")
				if b.N > 1 {
					slices.Sort(timings)
					b.ReportMetric(float64(timings[(95*b.N-1)/100].Nanoseconds()), "p95-ns/timed-request")
				}
				b.ReportMetric(float64(timeouts), "timeouts")
				b.ReportMetric(fetched/float64(b.N), "fetched/completed-request")
				b.ReportMetric(encounters/float64(b.N), "page-encounters/completed-request")
			})
		}
	}
}

// On these dense, reset-free inputs each endpoint delta is the sum of increments in (T-step,T].
// All three comparisons use the evaluated grid's Prometheus extrapolation factor.
func auditStoredRate(b *testing.B, hosts, ids []string, first, step int, want map[string]promExpected) {
	b.Helper()
	window := float64(step + 1)
	factor := (window / float64(step)) / window
	last := int64(promEpoch + promHistoryEnd)
	after := int64(promEpoch + first - step)
	rows := (last - after) / int64(step)
	var points [2]int64
	var maxAbsolute, maxRelative float64
	compared, changed := 0, 0
	for i, host := range hosts {
		for tier := range points {
			column, reads := storedCounterSums(b, host, ids[i], promCounter, tier, after, last, rows)
			points[tier] += reads
			for j, p := range column {
				expected := want[host].samples[j]
				if p.Value == nil || p.T != expected.time {
					b.Fatalf("tier %d at row %d returned missing or off-grid point %d, want %d", tier, j, p.T, expected.time)
				}
				value := *p.Value * factor
				if math.IsNaN(value) || math.IsInf(value, 0) || expected.value <= 0 {
					b.Fatalf("invalid audit values at %d: got %g, expected %g", p.T, value, expected.value)
				}
				if tier == 0 {
					if math.Float64bits(value) != math.Float64bits(expected.value) {
						b.Fatalf("fine sum disagrees with generated rate at %d: %.17g, want %.17g", p.T, value, expected.value)
					}
					continue
				}
				compared++
				if value != expected.value {
					changed++
				}
				absolute := math.Abs(value - expected.value)
				maxAbsolute = max(maxAbsolute, absolute)
				maxRelative = max(maxRelative, absolute/expected.value)
			}
		}
	}
	b.Logf("tier audit: compared=%d changed=%d finePoints=%d minutePoints=%d maxAbsolute=%.17g maxRelative=%.17g",
		compared, changed, points[0], points[1], maxAbsolute, maxRelative)
}

func storedCounterSums(t testing.TB, host, id, metric string, tier int, after, last, rows int64) ([]canon.Pt, int64) {
	t.Helper()
	params := daemon.DataParamsTier(metric, tier, after, last, rows, "sum")
	params.Set("scope_nodes", id)
	params.Set("options", "jsonwrap|unaligned")
	doc, err := td.DataV3(host, params)
	if err != nil {
		t.Fatal(err)
	}
	if !assertSelectedTier(t, doc, tier) {
		t.Fatalf("counter sum did not use the requested tier %d", tier)
	}
	reads, _ := strictTierPoints(t, doc)
	cols, err := canon.Columns(doc)
	if err != nil || len(cols) != 1 || int64(len(cols["load"])) != rows {
		t.Fatalf("tier %d has %d columns and %d rows, want one column and %d rows: %v",
			tier, len(cols), len(cols["load"]), rows, err)
	}
	return cols["load"], reads[tier]
}
