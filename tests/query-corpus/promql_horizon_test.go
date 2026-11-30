// SPDX-License-Identifier: GPL-3.0-or-later

package corpus

import (
	"net/url"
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
					factor := (float64(tc.width) / float64(last-first)) / float64(tc.width)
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
			t.Logf("evaluations=%d present=%d tier=%d points=%.0f partial-window rate=%.9g",
				1+duration/tc.grid, len(expected.samples), tc.tier, points, partialRate)
		})
	}
}
