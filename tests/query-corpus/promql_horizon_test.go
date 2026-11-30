// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/netdata/netdata/tests/query-corpus/fixture"
	"github.com/netdata/netdata/tests/query-corpus/stream"
)

// One-minute collection makes the first rollup hourly. The 180-day grid
// moves through different phases of each hour and contains exactly 200 ticks.
func checkPromTierHorizon(t *testing.T) {
	const origin = promEpoch - promEpoch%3600
	const start, duration, step = 86400, 180 * 86400, 78150
	const end = start + duration
	const slots = (end + 2*3600) / 60
	const host, metric = "promql-horizon", "corpus.horizon_total"
	const missing = (start + 50*step) / 3600
	const partial = (start+100*step)/3600 - 2
	gaugePresent := func(hour int) bool { return hour != missing && hour != missing+1 }
	counterPresent := func(slot int) bool { return (slot+59)/60 != partial || (slot-1)%60 < 30 }
	gauge := func(hour int) int { return 100 + hour%31 }
	increment := func(hour int) int { return 2 + hour%5 }

	conn := connect(t, host, guid(8557), stream.CapsLive)
	conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Hourly tier", Family: "fixture", Units: "units", UpdateEvery: 60})
	conn.Dimension("level", "absolute", 1, 1)
	conn.Dimension("events", "incremental", 1, 1)
	for slot := 1; slot <= slots; slot++ {
		hour := (slot + 59) / 60
		gaugeFlags, counterFlags := stream.FlagNotAnomalous, stream.FlagNotAnomalous
		if !gaugePresent(hour) {
			gaugeFlags = stream.FlagEmpty
		}
		if !counterPresent(slot) {
			counterFlags = stream.FlagEmpty
		}
		conn.Begin2(metric, 60, origin+int64(slot)*60)
		conn.Set2("level", strconv.Itoa(gauge(hour)), gaugeFlags)
		conn.Set2("events", strconv.Itoa(increment(hour)), counterFlags)
		conn.End2()
	}
	if err := conn.Flush(); err != nil {
		t.Fatal(err)
	}
	wait := func() {
		t.Helper()
		if _, err := td.WaitStoredRetention(host, metric, origin+60, origin+slots*60, 60*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	wait()
	if err := td.Restart(); err != nil {
		t.Fatal(err)
	}
	wait()

	const gaugeSelector = `corpus_horizon_total{netdata_host_name="promql-horizon",netdata_dimension_id="level"}`
	const counterSelector = `corpus_horizon_total{netdata_host_name="promql-horizon",netdata_dimension_id="events"}`
	const groupedIncrease = "sum by (netdata_host_name) (increase(" + counterSelector + "[6h]))"
	for _, tc := range []struct {
		name, expr, lookback string
		tier, cadence, width int
		grid                 int
	}{
		{"minute-gauge", gaugeSelector, "", 0, 60, 300, step},
		{"hour-gauge-default", gaugeSelector, "", 1, 3600, 300, step},
		{"hour-gauge-one-hour", gaugeSelector, "1h", 1, 3600, 3600, step},
		{"hour-gauge-at-every-page-boundary", gaugeSelector, "1h", 1, 3600, 3600, 1800},
		{"minute-six-hour-rate", "rate(" + counterSelector + "[6h])", "", 0, 60, 21600, step},
		{"hour-six-hour-rate", "rate(" + counterSelector + "[6h])", "", 1, 3600, 21600, step},
		{"hour-grouped-increase", groupedIncrease, "", 1, 3600, 21600, step},
		{"minute-five-minute-rate", "rate(" + counterSelector + "[5m])", "", 0, 60, 300, step},
		{"hour-five-minute-rate", "rate(" + counterSelector + "[5m])", "", 1, 3600, 300, step},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := url.Values{"query": {tc.expr}, "start": {strconv.Itoa(origin + start)}, "end": {strconv.Itoa(origin + end)},
				"step": {strconv.Itoa(tc.grid)}, "tier": {strconv.Itoa(tc.tier)}, "stats": {"all"}}
			if tc.lookback != "" {
				params.Set("lookback_delta", tc.lookback)
			}
			doc, err := td.PromQL("", true, params)
			if err != nil {
				t.Fatal(err)
			}
			expected := promExpected{}
			if tc.expr == gaugeSelector {
				expected.labels = map[string]any{"__name__": "corpus_horizon_total"}
			}
			var partialRate float64
			for tick := start; tick <= end; tick += tc.grid {
				last := tick / tc.cadence * tc.cadence
				var value float64
				if tc.expr == gaugeSelector {
					hour := (last + 3599) / 3600
					if last <= tick-tc.width || !gaugePresent(hour) {
						continue
					}
					value = float64(gauge(hour))
					if tc.tier == 0 {
						value = fixture.SNRoundTrip(value)
					}
				} else {
					// Each endpoint is present on the six-hour grid. The one
					// partial hour is interior. Fine adds only collected minutes.
					// A stored hourly record contributes its mean for the full
					// hour. Class B: this branch @ 1cf8b45d7d62cbc02b0abdf27b1a10d08d4cbbbc,
					// src/libnetdata/storage-point.h:46-66.
					first := ((tick-tc.width)/tc.cadence + 1) * tc.cadence
					if last <= first {
						continue
					}
					delta := 0
					for stamp := first + tc.cadence; stamp <= last; stamp += tc.cadence {
						if tc.tier != 0 || counterPresent(stamp/60) {
							delta += tc.cadence * increment((stamp+3599)/3600)
						}
					}
					factor := float64(tc.width) / float64(last-first)
					if tc.expr != groupedIncrease {
						factor /= float64(tc.width)
					}
					value = float64(delta) * factor
					if tick == start+100*step {
						partialRate = value
					}
				}
				expected.samples = append(expected.samples, promSample{int64(origin + tick), value})
			}
			rows := map[string]promExpected{}
			if len(expected.samples) != 0 {
				rows[host] = expected
			}
			checkPromRows(t, doc, "matrix", rows, false)
			points := onlyPromTierPoints(t, doc, tc.tier)
			t.Logf("evaluations=%d present=%d tier=%d points=%.0f partial-window value=%.9g",
				1+duration/tc.grid, len(expected.samples), tc.tier, points, partialRate)
			if *promRequireAutoTiers {
				// The fine source runs once a minute. Only the long explicit
				// lookback and six-hour functions can use hourly records here.
				expectedTier := 0
				if tc.grid >= 3600 && (tc.lookback == "1h" || tc.width == 21600) {
					expectedTier = 1
				}
				nativeAge := os.Getenv("PROMQL_QUALIFICATION_AUTO_TIERS") == "lookback"
				if tc.tier == expectedTier && !(nativeAge && tc.name == "minute-gauge") {
					params.Del("tier")
					automatic, err := td.PromQL("", true, params)
					if err != nil {
						t.Fatal(err)
					}
					checkPromRows(t, automatic, "matrix", rows, false)
					onlyPromTierPoints(t, automatic, expectedTier)
				}
				if nativeAge && tc.name == "hour-gauge-one-hour" {
					params.Del("tier")
					params.Del("lookback_delta")
					automatic, err := td.PromQL("", true, params)
					if err != nil {
						t.Fatal(err)
					}
					checkPromRows(t, automatic, "matrix", rows, false)
					t.Logf("implicit hourly selector: %d of 200 outputs, %.0f stored positions",
						len(expected.samples), onlyPromTierPoints(t, automatic, 1))
				}
			}
		})
	}
	if *promRequireAutoTiers && os.Getenv("PROMQL_QUALIFICATION_AUTO_TIERS") == "lookback" {
		t.Run("hour-implicit-counter-level", func(t *testing.T) {
			const firstHour, lastHour = 24, 28
			params := url.Values{"query": {counterSelector}, "start": {strconv.Itoa(origin + firstHour*3600 + 1800)},
				"end": {strconv.Itoa(origin + lastHour*3600 + 1800)}, "step": {"3600"}, "stats": {"all"}}
			want := promExpected{labels: map[string]any{"__name__": "corpus_horizon_total"}}
			level := 0
			for hour := 1; hour <= lastHour; hour++ {
				level += 3600 * increment(hour)
				if hour >= firstHour {
					want.samples = append(want.samples, promSample{int64(origin + hour*3600 + 1800), float64(level)})
				}
			}
			doc, err := td.PromQL("", true, params)
			if err != nil {
				t.Fatal(err)
			}
			checkPromRows(t, doc, "matrix", map[string]promExpected{host: want}, false)
			onlyPromTierPoints(t, doc, 1)
		})
	}
}

// One Parent request sees hourly history, a finer tail and a child with only fine samples.
func checkPromSelectorLookback(t *testing.T) {
	if os.Getenv("PROMQL_QUALIFICATION_AUTO_TIERS") != "lookback" {
		t.Skip("requires the implicit tier-lookback trial")
	}
	const origin = promEpoch - promEpoch%3600
	const metric, long, short = "corpus.selector_age", "promql-age-long", "promql-age-short"
	const selector = `corpus_selector_age{netdata_host_name=~"promql-age-(long|short)"}`
	charts := []fixture.Chart{
		fixture.Series(metric, metric, origin, 8*60+16, 60,
			func(i int) string { return strconv.Itoa(10 * ((i + 59) / 60)) },
			func(i int) string {
				if (i+59)/60 == 4 {
					return stream.FlagEmpty
				}
				return stream.FlagNotAnomalous
			}),
		fixture.Series(metric, metric, origin+2*3600+12*60, 4, 60,
			func(int) string { return "7" }, func(int) string { return stream.FlagNotAnomalous }),
	}
	hosts := []string{long, short}
	ready := func(i int) {
		t.Helper()
		if _, err := td.WaitStoredRetention(hosts[i], metric, charts[i].FirstT(), charts[i].LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
	}
	for i, ch := range charts {
		pushLiveBurst(t, hosts[i], guid(8564+i), ch)
		ready(i)
	}
	if err := td.Restart(); err != nil {
		t.Fatal(err)
	}
	for i := range charts {
		ready(i)
	}

	query := func(expr string, phase int, tier, age string) map[string]any {
		t.Helper()
		params := url.Values{"query": {expr}, "start": {strconv.Itoa(origin + 2*3600 + phase*60)},
			"end": {strconv.Itoa(origin + 8*3600 + phase*60)}, "step": {"3600"}, "stats": {"all"}}
		if tier != "" {
			params.Set("tier", tier)
		}
		if age != "" {
			params.Set("lookback_delta", age)
		}
		doc, err := td.PromQL("", true, params)
		if err != nil {
			t.Fatal(err)
		}
		return doc
	}
	for _, phase := range []int{18, 30} {
		for _, expr := range []string{selector, "timestamp(" + selector + ")", "sum by (netdata_host_name) (" + selector + ")"} {
			labels := map[string]any{}
			if expr == selector {
				labels["__name__"] = "corpus_selector_age"
			}
			rows := map[string]promExpected{}
			appendPoint := func(host string, tick, source int, value float64) {
				row := rows[host]
				row.labels = labels
				if expr == "timestamp("+selector+")" {
					value = float64(source)
				}
				row.samples = append(row.samples, promSample{int64(tick), value})
				rows[host] = row
			}
			for hour := 2; hour <= 8; hour++ {
				at := origin + hour*3600
				tick := at + phase*60
				switch {
				case hour == 8 && phase == 18:
					appendPoint(long, tick, at+16*60, fixture.SNRoundTrip(90))
				case hour < 8 && hour != 4:
					appendPoint(long, tick, at, float64(10*hour))
				}
				if hour == 2 && phase == 18 {
					appendPoint(short, tick, at+16*60, fixture.SNRoundTrip(7))
				}
			}
			doc := query(expr, phase, "", "")
			checkPromRows(t, doc, "matrix", rows, false)
			if expr == selector && phase == 30 {
				checkPromRows(t, query(expr, phase, "", "0"), "matrix", rows, false)
			}
			t.Logf("%s at +%dm: %d hourly-history values, %d short-child values", expr, phase,
				len(rows[long].samples), len(rows[short].samples))
		}
	}

	// The first evaluation predates the stored history. The second still sees the hourly predecessor.
	const late = origin + 2*3600 + 30*60
	for _, early := range []float64{-1, 0, 0.5} {
		first := strconv.FormatFloat(early, 'f', -1, 64)
		t.Run("start-"+first, func(t *testing.T) {
			params := url.Values{"query": {"timestamp(" + selector + ")"}, "start": {first}, "end": {strconv.Itoa(late)},
				"step": {strconv.FormatFloat(late-early, 'f', -1, 64)}, "stats": {"all"}}
			doc, err := td.PromQL("", true, params)
			if err != nil {
				t.Fatal(err)
			}
			want := promExpected{samples: []promSample{{late, origin + 2*3600}}}
			checkPromRows(t, doc, "matrix", map[string]promExpected{long: want}, false)
		})
	}
	// Both controls use the identical hour grid. Explicit five minutes selects
	// base input; forcing hourly input leaves each off-hour evaluation empty.
	doc := query("timestamp("+selector+")", 30, "", "5m")
	want := promExpected{}
	for hour := 2; hour < 8; hour++ {
		// This minute falls inside the empty fourth hour.
		if hour == 3 {
			continue
		}
		tick := int64(origin + hour*3600 + 30*60)
		want.samples = append(want.samples, promSample{tick, float64(tick)})
	}
	checkPromRows(t, doc, "matrix", map[string]promExpected{long: want}, false)
	onlyPromTierPoints(t, doc, 0)
	checkPromRows(t, query(selector, 30, "1", ""), "matrix", nil, false)
}

func checkPromTierPageGap(t *testing.T) {
	const host, metric = "promql-page-gap", "corpus.page_gap"
	const last = promEpoch + 180
	// The restart closes the page at last. The next page starts two
	// intervals later, so the missing minute has no stored empty slot.
	for _, base := range []int64{promEpoch, last + 60} {
		ch := fixture.Series(metric, metric, base, 3, 60,
			func(i int) string { return strconv.Itoa(int((base-promEpoch)/60) + i) },
			func(int) string { return stream.FlagNotAnomalous })
		pushLiveBurst(t, host, guid(8558), ch)
		if _, err := td.WaitStoredRetention(host, metric, promEpoch+60, ch.LastT(), 30*time.Second); err != nil {
			t.Fatal(err)
		}
		if err := td.Restart(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := td.WaitStoredRetention(host, metric, promEpoch+60, last+240, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	const selector = `corpus_page_gap{netdata_host_name="promql-page-gap"}`
	for _, expr := range []string{selector, "floor(" + selector + ")"} {
		params := url.Values{"query": {expr}, "tier": {"0"}, "start": {strconv.Itoa(last)},
			"end": {strconv.Itoa(last + 120)}, "step": {"30"}, "stats": {"all"}}
		doc, err := td.PromQL("", true, params)
		if err != nil {
			t.Fatal(err)
		}
		want := promExpected{samples: []promSample{{last, 3}, {last + 30, 3}, {last + 120, 5}}}
		if expr == selector {
			want.labels = map[string]any{"__name__": "corpus_page_gap"}
		}
		checkPromRows(t, doc, "matrix", map[string]promExpected{host: want}, false)
		points := onlyPromTierPoints(t, doc, 0)
		if expr == selector && points != 4 {
			t.Fatalf("read %.0f stored points, want three on the first page and one on the second", points)
		}
	}
}

// The three series have only their rollups. Two changed cadence after the shared grid.
func checkPromRetainedSelectorAge(t *testing.T) {
	if os.Getenv("PROMQL_QUALIFICATION_AUTO_TIERS") != "lookback" {
		t.Skip("requires the implicit tier-lookback trial")
	}
	const origin = promEpoch - promEpoch%3600
	const metric = "corpus.retained_age"
	const sel = "corpus_retained_age"
	const first = origin + 2*3600 + 7*60
	const last = first + 3*1800
	type child struct {
		host       string
		step, base int
	}
	children := []child{{"promql-ten-minute", 10, 100}, {"promql-hourly", 60, 1000}, {"promql-changed", 60, 10000}}
	source := openPromTierFixture(t, t.TempDir(), 60)
	for i, ch := range children {
		connectChild := func() *stream.Conn {
			t.Helper()
			conn, err := stream.Connect(source.Addr, source.StreamKey, stream.HostInfo{Hostname: ch.host, MachineGUID: guid(8567 + i)}, stream.CapsLive)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			return conn
		}
		conn := connectChild()
		write := func(first, end, step int) {
			t.Helper()
			conn.DefineChart(stream.Chart{ID: metric, Context: metric, Title: "Retained selector", Family: "fixture", Units: "units", UpdateEvery: step})
			conn.Dimension("level", "absolute", 1, 1)
			period := step * 60
			for at := first + step; at <= end; at += step {
				conn.Begin2(metric, step, int64(origin+at))
				conn.Set2("level", strconv.Itoa(ch.base+(at+period-1)/period), stream.FlagNotAnomalous)
				conn.End2()
			}
			if err := conn.Flush(); err != nil {
				t.Fatal(err)
			}
			waitPromFixtureTier(t, source, ch.host, metric, 0, int64(origin+ch.step), int64(origin+end))
		}
		switch i {
		case 0:
			// Seal the last ten-minute record before starting a fresh hourly bucket.
			const split = 6*3600 + 60
			write(0, split, ch.step)
			if err := source.Restart(); err != nil {
				t.Fatal(err)
			}
			conn = connectChild()
			write(split, 9*3600, 60)
		case 2:
			// The two-hour endpoint is the last record of a sealed page. No descriptor
			// for it intersects a five-minute query beginning at two hours and 37 minutes.
			const split = 2*3600 + 60
			write(0, split, ch.step)
			if err := source.Restart(); err != nil {
				t.Fatal(err)
			}
			conn = connectChild()
			write(split, 6*3600, ch.step)
			write(6*3600, 8*3600, 10)
		default:
			write(0, 6*3600, ch.step)
		}
	}
	if err := source.Stop(); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(source.Opts.RunDir, "cache")
	restore := t.TempDir()
	cache := filepath.Join(restore, "cache")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	copyPromFixtureCatalogue(t, src, cache)
	if err := os.CopyFS(filepath.Join(cache, "dbengine-tier1"), os.DirFS(filepath.Join(src, "dbengine-tier1"))); err != nil {
		t.Fatal(err)
	}
	d := openPromTierFixture(t, restore, 60)
	for _, ch := range children {
		bounds := waitPromFixtureTier(t, d, ch.host, metric, 1, first-3600, last)
		if bounds[0].FirstEntry != 0 || bounds[0].LastEntry != 0 {
			t.Fatalf("%s still has base data: %+v", ch.host, bounds)
		}
	}
	for _, expr := range []string{sel, "timestamp(" + sel + ")", "sum(" + sel + ")"} {
		want := map[string]promExpected{}
		for tick := first; tick <= last; tick += 1800 {
			var sum int
			for _, ch := range children {
				period := 60 * ch.step
				ts := tick - tick%period
				val := ch.base + (ts-origin)/period
				sum += val
				if expr == "sum("+sel+")" {
					continue
				}
				row := want[ch.host]
				if expr == sel {
					row.labels = map[string]any{"__name__": sel}
				} else {
					val = ts
				}
				row.samples = append(row.samples, promSample{int64(tick), float64(val)})
				want[ch.host] = row
			}
			if expr == "sum("+sel+")" {
				row := want[""]
				row.samples = append(row.samples, promSample{int64(tick), float64(sum)})
				want[""] = row
			}
		}
		for _, mode := range []string{"forced-hour-age", "automatic"} {
			t.Run(mode+"/"+expr, func(t *testing.T) {
				params := url.Values{"query": {expr}, "start": {strconv.Itoa(first)}, "end": {strconv.Itoa(last)}, "step": {"1800"}, "stats": {"all"}}
				if mode == "forced-hour-age" {
					params.Set("tier", "1")
					params.Set("lookback_delta", "1h")
				}
				doc, err := d.PromQL("", true, params)
				if err != nil {
					t.Fatal(err)
				}
				checkPromRows(t, doc, "matrix", want, false)
				onlyPromTierPoints(t, doc, 1)
				// The value at a shared timestamp must survive a change of either query bound.
				const single = first + 1800
				params.Set("start", strconv.Itoa(single))
				params.Set("end", strconv.Itoa(single))
				doc, err = d.PromQL("", true, params)
				if err != nil {
					t.Fatal(err)
				}
				at := map[string]promExpected{}
				for host, row := range want {
					at[host] = promExpected{labels: row.labels, samples: row.samples[1:2]}
				}
				checkPromRows(t, doc, "matrix", at, false)
				onlyPromTierPoints(t, doc, 1)
				if mode == "automatic" && expr == sel {
					params.Set("lookback_delta", "5m")
					doc, err = d.PromQL("", true, params)
					if err != nil {
						t.Fatal(err)
					}
					checkPromRows(t, doc, "matrix", nil, false)
				}
			})
		}
	}
	t.Run("hourly-grid-sum", func(t *testing.T) {
		// The unchanged hourly child qualifies for promotion on this grid. The two changed children use the retained plan.
		const start = first + 1800
		params := url.Values{"query": {"sum(" + sel + ")"}, "start": {strconv.Itoa(start)}, "end": {strconv.Itoa(last)}, "step": {"3600"}, "stats": {"all"}}
		doc, err := d.PromQL("", true, params)
		if err != nil {
			t.Fatal(err)
		}
		var sum promExpected
		for tick := start; tick <= last; tick += 3600 {
			value := 0
			for _, ch := range children {
				value += ch.base + (tick-origin)/(60*ch.step)
			}
			sum.samples = append(sum.samples, promSample{int64(tick), float64(value)})
		}
		checkPromRows(t, doc, "matrix", map[string]promExpected{"": sum}, false)
		onlyPromTierPoints(t, doc, 1)
	})
	t.Run("narrow-record-before-hourly-history", func(t *testing.T) {
		const host = "promql-ten-minute"
		const endpoint = origin + 6*3600
		const before, after = endpoint + 7*60, endpoint + 17*60
		query := "timestamp(" + sel + `{netdata_host_name="` + host + `"})`
		params := url.Values{"query": {query}, "start": {strconv.Itoa(before)}, "end": {strconv.Itoa(after)}, "step": {"600"}, "stats": {"all"}}
		// The stored ten-minute record expires even though the latest collection yields hourly records.
		rows := map[string]promExpected{host: {samples: []promSample{{before, endpoint}}}}
		doc, err := d.PromQL("", true, params)
		if err != nil {
			t.Fatal(err)
		}
		checkPromRows(t, doc, "matrix", rows, false)
		onlyPromTierPoints(t, doc, 1)
		params.Set("tier", "1")
		params.Set("lookback_delta", "1h")
		doc, err = d.PromQL("", true, params)
		if err != nil {
			t.Fatal(err)
		}
		rows[host] = promExpected{samples: []promSample{{before, endpoint}, {after, endpoint}}}
		checkPromRows(t, doc, "matrix", rows, false)
	})
}
