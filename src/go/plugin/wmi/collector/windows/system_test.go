// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

func TestReadSystem(t *testing.T) {
	valid := func(v uint64) sample {
		return sample{
			value: v,
			valid: true,
		}
	}
	// The host's clock in the WinRM row reads 2022-06-18 04:26:40.005 UTC; the
	// poller sends the query 1 s earlier by its clock.
	sent := time.Date(2022, 6, 18, 4, 26, 39, 5000000, time.UTC)
	offset := func(d time.Duration) clockOffset {
		return clockOffset{
			value: d,
			valid: true,
		}
	}
	for name, tc := range map[string]struct {
		rows       queryResult
		timing     queryTiming
		want       systemCounters
		wantUsable bool
	}{
		"WinRM text": {
			rows: fixtureRows(map[string]any{
				"Processes":             "138",
				"Threads":               "1328",
				"ContextSwitchesPersec": "746215952",
				"ProcessorQueueLength":  "2",
				"SystemUpTime":          "133000000000000000",
				"Timestamp_Object":      "133000000000050000",
				"Frequency_Object":      "10000000",
			}),
			// The host read its clock 1 s after the query was sent by the
			// poller's clock; the poller compares it with the middle of the
			// 400 ms query.
			timing: queryTiming{
				sent:     sent,
				duration: 400 * time.Millisecond,
			},
			want: systemCounters{
				processes:       valid(138),
				threads:         valid(1328),
				contextSwitches: valid(746215952),
				processorQueue:  valid(2),
				uptime:          valid(5),
				clockOffset:     offset(800 * time.Millisecond),
			},
			wantUsable: true,
		},
		"a host clock behind the poller's": {
			rows: fixtureRows(map[string]any{
				"Timestamp_Object": uint64(133000000000050000),
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent: sent.Add(3 * time.Second),
			},
			want: systemCounters{
				clockOffset: offset(-2 * time.Second),
			},
			wantUsable: true,
		},
		"a query that took the bound still gives a clock offset": {
			rows: fixtureRows(map[string]any{
				"Timestamp_Object": uint64(133000000000050000),
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent:     sent,
				duration: time.Second,
			},
			want: systemCounters{
				clockOffset: offset(500 * time.Millisecond),
			},
			wantUsable: true,
		},
		"a slower query leaves the clock offset out": {
			rows: fixtureRows(map[string]any{
				"Processes":        uint32(69),
				"Timestamp_Object": uint64(133000000000050000),
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent:     sent,
				duration: time.Second + time.Nanosecond,
			},
			want: systemCounters{
				processes: valid(69),
			},
			wantUsable: true,
		},
		"a host clock before 1970 gives a clock offset": {
			// 1969-12-31 23:59:59 UTC.
			rows: fixtureRows(map[string]any{
				"Timestamp_Object": uint64(116444735990000000),
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent: time.Date(1970, 1, 1, 0, 0, 1, 0, time.UTC),
			},
			want: systemCounters{
				clockOffset: offset(-2 * time.Second),
			},
			wantUsable: true,
		},
		"a host clock centuries off leaves the clock offset out": {
			// 1601-01-01 UTC, beyond the range of a duration from the poller's clock.
			rows: fixtureRows(map[string]any{
				"Timestamp_Object": uint64(0),
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent: sent,
			},
		},
		"a timestamp Windows would reject leaves the clock offset out": {
			rows: fixtureRows(map[string]any{
				"Timestamp_Object": uint64(math.MaxInt64) + 1,
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent: sent,
			},
		},
		"a boot time after the sample leaves uptime out": {
			rows: fixtureRows(map[string]any{
				"Processes":        uint32(69),
				"SystemUpTime":     uint64(133000000000000001),
				"Timestamp_Object": uint64(133000000000000000),
				"Frequency_Object": uint64(10000000),
			}),
			timing: queryTiming{
				sent: sent.Add(-5 * time.Millisecond),
			},
			want: systemCounters{
				processes:   valid(69),
				clockOffset: offset(time.Second),
			},
			wantUsable: true,
		},
		"a zero frequency leaves uptime and the clock offset out": {
			rows: fixtureRows(map[string]any{
				"SystemUpTime":     uint64(0),
				"Timestamp_Object": uint64(10000000),
				"Frequency_Object": uint64(0),
			}),
			timing: queryTiming{
				sent: sent,
			},
		},
		"another frequency leaves the clock offset out": {
			rows: fixtureRows(map[string]any{
				"SystemUpTime":     uint64(0),
				"Timestamp_Object": uint64(133000000000050000),
				"Frequency_Object": uint64(1000),
			}),
			timing: queryTiming{
				sent: sent,
			},
			want: systemCounters{
				uptime: valid(133000000000050000),
			},
			wantUsable: true,
		},
		"an uptime beyond the millisecond range is left out": {
			rows: fixtureRows(map[string]any{
				"SystemUpTime":     uint64(0),
				"Timestamp_Object": uint64(math.MaxUint64),
				"Frequency_Object": uint64(1),
			}),
			timing: queryTiming{
				sent: sent,
			},
		},
		"more than one instance": {
			rows: fixtureRows(systemRow(), systemRow()),
			timing: queryTiming{
				sent: sent,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var o observations
			assert.Equal(t, tc.wantUsable, o.readSystem(tc.rows.rows, tc.timing))
			assert.Equal(t, tc.want, o.system)
		})
	}
}

// TestCollector_SystemCountersFeedNativeDimensions checks that each counter of
// the system group reaches the native chart dimension that reads it
// (src/collectors/windows.plugin/perflib-processes.c, do_processes and
// do_processor_queue, and perflib-terminal-services.c), and that uptime arrives
// in milliseconds since boot, as GetSystemUptime.c sends GetTickCount64().
func TestCollector_SystemCountersFeedNativeDimensions(t *testing.T) {
	native := map[string]nativeDimension{
		"Processes":             {"system.processes", "running"},
		"Threads":               {"system.threads", "threads"},
		"ContextSwitchesPersec": {"system.ctxt", "switches"},
		"ProcessorQueueLength":  {"system.processor_queue_length", "threads"},
	}
	row := systemRow()
	boot, now, frequency := row["SystemUpTime"].(uint64), row["Timestamp_Object"].(uint64), row["Frequency_Object"].(uint64)
	want := map[nativeDimension]float64{
		{"system.uptime", "uptime"}: float64((now - boot) * 1000 / frequency),
	}
	for property, dimension := range native {
		want[dimension] = float64(row[property].(uint32))
	}
	// The system group also reads the Terminal Services counter set, whose
	// counters src/collectors/windows.plugin/perflib-terminal-services.c charts.
	sessions := terminalServicesRow()
	for property, dimension := range map[string]nativeDimension{
		"ActiveSessions":   {"terminal_services.sessions", "active"},
		"InactiveSessions": {"terminal_services.sessions", "inactive"},
	} {
		want[dimension] = float64(sessions[property].(uint32))
	}

	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: timedQueryResults(),
			}, nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})
		output := collect(c.UpdateEvery)
		samples := parseSamples(t, output)

		got := make(map[nativeDimension]float64)
		for id, chart := range parseCharts(t, output) {
			for dimension, value := range samples[id] {
				if _, ok := want[nativeDimension{chart.context, dimension}]; ok {
					got[nativeDimension{chart.context, dimension}] = value
				}
			}
		}
		assert.Equal(t, want, got)
	})
}

// querySessionFunc answers each query with a function, which can act on the
// poller's clock while the query runs.
type querySessionFunc func(wql string) ([]map[string]any, error)

func (f querySessionFunc) Query(_ context.Context, wql string) ([]map[string]any, error) {
	return f(wql)
}

func (querySessionFunc) Close() {}

// TestCollector_JobV2ClockOffset checks the host's clock offset through the V2
// job path. The host reads its clock in the middle of each System query, so the
// chart shows exactly how far the host's clock is ahead of the poller's, in
// milliseconds. A query that took longer than a second leaves a gap; a run of
// such queries longer than the default chart expiry and the metric store's
// retention keeps the chart, which shows the offset again with the next fast
// query.
func TestCollector_JobV2ClockOffset(t *testing.T) {
	// fileTime is a FILETIME: 100 ns ticks since 1601-01-01 UTC, 11644473600
	// seconds before the Unix epoch.
	fileTime := func(clock time.Time) uint64 {
		return uint64(clock.UnixNano()/100) + 11644473600*10000000
	}
	type collection struct {
		queryTime time.Duration
		hostAhead time.Duration
		// wantMilliseconds is the charted offset, when the collection has one.
		wantMilliseconds []float64
	}
	collections := []collection{
		{queryTime: 300 * time.Millisecond, hostAhead: 2500 * time.Millisecond, wantMilliseconds: []float64{2500}},
		{queryTime: time.Second, hostAhead: -750 * time.Millisecond, wantMilliseconds: []float64{-750}},
	}
	for range 21 {
		collections = append(collections, collection{queryTime: time.Second + time.Microsecond, hostAhead: time.Minute})
	}
	collections = append(collections, collection{hostAhead: 1234567 * time.Microsecond, wantMilliseconds: []float64{1234.567}})

	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		poller := time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)
		c.now = func() time.Time { return poller }
		var queryTime, hostAhead time.Duration
		results := timedQueryResults()
		c.newSession = func(context.Context) (querySession, error) {
			return querySessionFunc(func(wql string) ([]map[string]any, error) {
				if wql != querySystem {
					return results[wql].rows, results[wql].err
				}
				row := systemRow()
				row["Timestamp_Object"] = fileTime(poller.Add(queryTime/2 + hostAhead))
				poller = poller.Add(queryTime)
				return fixtureRows(row).rows, nil
			}), nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})

		var chartID string
		var dimension wireDimension
		for i, tc := range collections {
			queryTime, hostAhead = tc.queryTime, tc.hostAhead
			output := collect((i + 1) * c.UpdateEvery)
			for id, chart := range parseCharts(t, output) {
				// An obsolete chart is sent again without its dimension.
				if chart.context == "wmi.clock_offset" && len(chart.dimensions) == 1 {
					chartID, dimension = id, chart.dimensions[0]
				}
			}
			require.NotEmpty(t, chartID, "the clock offset chart is defined with the first collection")
			for line := range strings.Lines(output) {
				obsolete := strings.HasPrefix(line, "CHART '"+chartID+"'") && strings.Contains(line, "obsolete")
				assert.False(t, obsolete, "collection %d: %s", i+1, line)
			}
			var gotMilliseconds []float64
			if value, ok := parseSamples(t, output)[chartID][dimension.name]; ok {
				shown := value * float64(dimension.multiplier) / float64(dimension.divisor)
				gotMilliseconds = append(gotMilliseconds, shown)
			}
			assert.Equal(t, tc.wantMilliseconds, gotMilliseconds, "collection %d", i+1)
			time.Sleep(time.Duration(c.UpdateEvery) * time.Second)
		}
	})
}
