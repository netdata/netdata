// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"context"
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		address string
		wantErr bool
	}{
		"default":       {address: New().Address},
		"empty address": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Cleanup(t.Context())
			c.Address = tc.address
			err := c.Init(t.Context())
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, response := range map[string][]byte{
		"online":             readFile(t, "testdata/status.txt"),
		"communication lost": readFile(t, "testdata/status_commlost.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			conn := &mockApcupsdConn{
				response: response,
			}
			c := newTestCollector(t, conn)
			require.NoError(t, c.Check(t.Context()))
			assert.Equal(t, 1, conn.requests)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			require.NoError(t, collectOnce(t, c))
			assert.Equal(t, 1, conn.connects)
			assert.Equal(t, 2, conn.requests)
			assert.Zero(t, conn.disconnects)

			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.Equal(t, 1, conn.disconnects)
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		conn            mockApcupsdConn
		wantDisconnects int
	}{
		"connect": {conn: mockApcupsdConn{
			connectErr: errors.New("connection failed"),
		}},
		"transport": {conn: mockApcupsdConn{
			statusErr: errors.New("read failed"),
		}, wantDisconnects: 1},
		"no status": {conn: mockApcupsdConn{
			response: []byte("BCHARGE: 42\n"),
		}},
		"unavailable status": {conn: mockApcupsdConn{
			response: []byte("STATUS: N/A\n"),
		}},
		"invalid reading": {conn: mockApcupsdConn{
			response: []byte("STATUS: ONLINE\nLINEV: invalid\n"),
		}},
		"invalid nominal voltage": {conn: mockApcupsdConn{
			response: []byte("STATUS: ONLINE\nNOMOUTV: invalid\n"),
		}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			probe := tc.conn
			c := newTestCollector(t, &probe)
			require.Error(t, c.Check(t.Context()))
			assert.Equal(t, tc.wantDisconnects, probe.disconnects)

			c = newTestCollector(t, &tc.conn)
			require.Error(t, collectOnce(t, c))
			assert.Equal(t, tc.wantDisconnects, tc.conn.disconnects)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &mockApcupsdConn{
		response:  []byte("STATUS: ONLINE\n"),
		onRequest: cancel,
	}
	c := newTestCollector(t, conn)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, 1, conn.requests)
}

func TestCollector_Reconnect(t *testing.T) {
	conn := &mockApcupsdConn{
		response: []byte("STATUS: ONLINE\n"),
	}
	c := newTestCollector(t, conn)
	require.NoError(t, collectOnce(t, c))

	conn.statusErr = errors.New("lost connection")
	require.ErrorIs(t, collectOnce(t, c), conn.statusErr)
	assert.Equal(t, 1, conn.disconnects)
	assert.EqualValues(t, 1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	conn.statusErr = nil
	conn.response = []byte("STATUS: ONBATT\n")
	require.NoError(t, collectOnce(t, c))
	assert.Equal(t, 2, conn.connects)
	assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	flags, ok := c.MetricStore().Read().StateSet("ups_status", nil)
	require.True(t, ok)
	assert.True(t, flags.States["ONBATT"])
	assert.False(t, flags.States["ONLINE"])
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		response    []byte
		active      []string
		selftest    string
		batteryDate time.Time
		readings    map[string]float64
	}{
		"online": {
			response:    readFile(t, "testdata/status.txt"),
			active:      []string{"ONLINE"},
			selftest:    "NO",
			batteryDate: time.Date(1999, 7, 31, 0, 0, 0, 0, time.UTC),
			readings: map[string]float64{
				"ups_battery_charge":          10000,
				"ups_battery_voltage":         2790,
				"ups_battery_voltage_nominal": 2400,
				"ups_input_frequency":         5000,
				"ups_input_voltage":           23530,
				"ups_input_voltage_max":       23920,
				"ups_input_voltage_min":       23400,
				"ups_temperature":             3279,
				"ups_load":                    5580,
				"ups_load_percent":            930,
				"ups_output_voltage":          23660,
				"ups_timeleft":                780000,
			},
		},
		"communication lost": {
			response: readFile(t, "testdata/status_commlost.txt"),
			active:   []string{"COMMLOST"},
		},
		"stale readings during shutdown": {
			response: []byte("STATUS: SHUTTING DOWN\nSELFTEST: OK\nLINEV: 230\nBATTDATE: 2020-01-30\n"),
			active:   []string{"SHUTTING_DOWN"},
		},
		"simultaneous flags and partial readings": {
			response: []byte(
				"STATUS: ONBATT LOWBATT NEW\nSELFTEST: BT\nBCHARGE: 0\nLINEV: N/A\nLOADPCT: 8.5\nBATTDATE: invalid\n",
			),
			active:   []string{"ONBATT", "LOWBATT"},
			selftest: "BT",
			readings: map[string]float64{"ups_battery_charge": 0, "ups_load_percent": 850},
		},
		"unrecognized codes": {
			response: []byte("STATUS: NEW\nSELFTEST: ZZ\n"),
			selftest: "ZZ",
		},
		"unknown self-test and ISO battery date": {
			response:    []byte("STATUS: ONLINE\nSELFTEST: ??\nBATTDATE: 2020-01-30\nTIMELEFT: 4.25 Minutes\n"),
			active:      []string{"ONLINE"},
			selftest:    "UNK",
			batteryDate: time.Date(2020, 1, 30, 0, 0, 0, 0, time.UTC),
			readings:    map[string]float64{"ups_timeleft": 25500},
		},
		"non-finite readings": {
			response: []byte(
				"STATUS: TRIM ONLINE\nLINEV: Inf\nITEMP: NaN\nOUTPUTV: 1e20\nNOMPOWER: 1e308\nLOADPCT: 20\n",
			),
			active:   []string{"TRIM", "ONLINE"},
			readings: map[string]float64{"ups_load_percent": 2000},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &mockApcupsdConn{
				response: tc.response,
			})
			before := time.Now()
			require.NoError(t, collectOnce(t, c))
			after := time.Now()

			flags, ok := c.MetricStore().Read().StateSet("ups_status", nil)
			require.True(t, ok)
			wantFlags := make(map[string]bool)
			for _, flag := range upsStatuses {
				wantFlags[flag] = slices.Contains(tc.active, flag)
			}
			assert.Equal(t, wantFlags, flags.States)

			readings := make(map[string]float64)
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
					if name != "ups_status" && !math.IsNaN(value) {
						readings[name] = value
					}
				})
			want := make(map[string]float64)
			maps.Copy(want, tc.readings)
			if tc.selftest != "" {
				for _, code := range upsSelftestStatuses {
					want["selftest_"+code] = 0
					if code == tc.selftest {
						want["selftest_"+code] = 1
					}
				}
			}
			if !tc.batteryDate.IsZero() {
				const key = "ups_battery_seconds_since_replacement"
				require.Contains(t, readings, key)
				assert.GreaterOrEqual(t, readings[key], math.Floor(before.Sub(tc.batteryDate).Seconds()))
				assert.LessOrEqual(t, readings[key], math.Floor(after.Sub(tc.batteryDate).Seconds()))
				delete(readings, key)
			}
			assert.Equal(t, want, readings)
		})
	}
}

func TestCollector_ChartLifecycle(t *testing.T) {
	full := readFile(t, "testdata/status.txt")
	lost := readFile(t, "testdata/status_commlost.txt")
	conn := &mockApcupsdConn{
		response: full,
	}
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)

	contexts := make(map[string]string)
	poll := func(response []byte, statusOnly bool) {
		t.Helper()
		conn.response = response
		first := len(contexts) == 0
		plan := collecttest.CollectPlan(t, c, engine)
		updated := make(map[string][]string)
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.True(t, first, "unexpected chart creation after the first poll")
				assert.Empty(t, a.Labels)
				contexts[a.ChartID] = a.Meta.Context
			case chartengine.UpdateChartAction:
				ctx := contexts[a.ChartID]
				for _, v := range a.Values {
					updated[ctx] = append(updated[ctx], v.Name)
					wantGap := statusOnly && !slices.Contains(upsStatuses, v.Name)
					assert.Equal(t, wantGap, v.IsEmpty, "%s/%s", ctx, v.Name)
				}
			case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
				t.Fatalf("unexpected removal: %v", a)
			}
		}
		for ctx, chart := range charts {
			names, static, err := collecttest.ChartDimensionNames(chart, nil)
			require.NoError(t, err)
			require.True(t, static)
			assert.ElementsMatch(t, names, updated[ctx], ctx)
		}
	}
	// All static dimensions exist from the first scheduled poll, including during a long loss of contact.
	poll(lost, true)
	poll(full, false)
	for range 22 { // beyond chart expiry and the store's series and descriptor retention
		poll(lost, true)
	}
	poll(full, false)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func collectOnce(t *testing.T, c *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(t.Context()); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func newTestCollector(t *testing.T, conn *mockApcupsdConn) *Collector {
	t.Helper()
	c := New()
	c.newConn = func(Config) apcupsdConn { return conn }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type mockApcupsdConn struct {
	response                        []byte
	connectErr, statusErr           error
	onRequest                       func()
	connects, requests, disconnects int
}

func (m *mockApcupsdConn) connect() error {
	m.connects++
	return m.connectErr
}

func (m *mockApcupsdConn) disconnect() error {
	m.disconnects++
	return nil
}

func (m *mockApcupsdConn) status() ([]byte, error) {
	m.requests++
	if m.onRequest != nil {
		m.onRequest()
	}
	return m.response, m.statusErr
}
