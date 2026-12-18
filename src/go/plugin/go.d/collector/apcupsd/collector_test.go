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
	tests := map[string]struct {
		config  Config
		wantErr string
	}{
		"default config": {
			config: New().Config,
		},
		"empty address": {
			config: Config{
				Timeout: New().Timeout,
			},
			wantErr: "config validation: address is not set",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = tc.config

			err := c.Init(t.Context())
			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string][]byte{
		"online":             readFile(t, "testdata/status.txt"),
		"communication lost": readFile(t, "testdata/status_commlost.txt"),
	}
	for name, response := range tests {
		t.Run(name, func(t *testing.T) {
			client := &fakeClient{
				response: response,
			}
			c := newTestCollector(t, client)

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			// Collect after Check does not close the client.
			require.NoError(t, collectOnce(t, c))
			assert.Equal(t, 2, client.requests)
			assert.Zero(t, client.closes)

			c.Cleanup(t.Context())
			assert.Equal(t, 1, client.closes)
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		client  fakeClient
		wantErr string
	}{
		"request": {
			client: fakeClient{
				err: errors.New("connection refused"),
			},
			wantErr: "connection refused",
		},
		"no status": {
			client: fakeClient{
				response: []byte("BCHARGE: 42\n"),
			},
			wantErr: "apcupsd status report has no STATUS value",
		},
		"unavailable status": {
			client: fakeClient{
				response: []byte("STATUS: N/A\n"),
			},
			wantErr: "apcupsd status report has no STATUS value",
		},
		"invalid reading": {
			// The error quotes the line as sent, without its line ending.
			client: fakeClient{
				response: []byte("STATUS: ONLINE\nLINEV: invalid \r\n"),
			},
			wantErr: "parse apcupsd status: line 'LINEV: invalid ': ",
		},
		"invalid nominal output voltage": {
			client: fakeClient{
				response: []byte("STATUS: ONLINE\nNOMOUTV: invalid\n"),
			},
			wantErr: "parse apcupsd status: line 'NOMOUTV: invalid': ",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &tc.client)

			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			assert.ErrorContains(t, collectOnce(t, c), tc.wantErr)

			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &fakeClient{
		response: []byte("STATUS: ONLINE\n"),
		onStatus: cancel,
	}
	c := newTestCollector(t, client)

	// Canceled while the request is in flight.
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	// Canceled before the request.
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, 1, client.requests)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		response     []byte
		wantFlags    []string
		wantSelftest string
		wantReadings map[string]float64
	}{
		"online": {
			response:     readFile(t, "testdata/status.txt"),
			wantFlags:    []string{"ONLINE"},
			wantSelftest: "NO",
			wantReadings: map[string]float64{
				"ups_battery_charge":                    10000,
				"ups_battery_voltage":                   2790,
				"ups_battery_voltage_nominal":           2400,
				"ups_battery_seconds_since_replacement": 9170 * 86400, // since 1999-07-31
				"ups_input_frequency":                   5000,
				"ups_input_voltage":                     23530,
				"ups_input_voltage_max":                 23920,
				"ups_input_voltage_min":                 23400,
				"ups_temperature":                       3279,
				"ups_load":                              5580,
				"ups_load_percent":                      930,
				"ups_output_voltage":                    23660,
				"ups_timeleft":                          780000,
			},
		},
		"communication lost": {
			response:  readFile(t, "testdata/status_commlost.txt"),
			wantFlags: []string{"COMMLOST"},
		},
		"stale readings during shutdown": {
			response:  []byte("STATUS: SHUTTING DOWN\nSELFTEST: OK\nLINEV: 230\nBATTDATE: 2020-01-30\n"),
			wantFlags: []string{"SHUTTING_DOWN"},
		},
		"simultaneous flags and partial readings": {
			response: []byte(
				"STATUS: ONBATT LOWBATT NEW\nSELFTEST: BT\nBCHARGE: 0\nLINEV: N/A\nLOADPCT: 8.5\nBATTDATE: invalid\n",
			),
			wantFlags:    []string{"ONBATT", "LOWBATT"},
			wantSelftest: "BT",
			wantReadings: map[string]float64{
				"ups_battery_charge": 0,
				"ups_load_percent":   850,
			},
		},
		"unrecognized codes": {
			response:     []byte("STATUS: NEW\nSELFTEST: ZZ\n"),
			wantSelftest: "ZZ",
		},
		"unknown self-test and ISO battery date": {
			response:     []byte("STATUS: ONLINE\nSELFTEST: ??\nBATTDATE: 2020-01-30\nTIMELEFT: 4.25 Minutes\n"),
			wantFlags:    []string{"ONLINE"},
			wantSelftest: "UNK",
			wantReadings: map[string]float64{
				"ups_battery_seconds_since_replacement": 1682 * 86400, // since 2020-01-30
				"ups_timeleft":                          25500,
			},
		},
		"non-finite and out-of-range readings": {
			response: []byte(
				"STATUS: TRIM ONLINE\nLINEV: Inf\nITEMP: NaN\nOUTPUTV: 1e20\nNOMPOWER: 1e308\nLOADPCT: 20\n",
			),
			wantFlags: []string{"TRIM", "ONLINE"},
			wantReadings: map[string]float64{
				"ups_load_percent": 2000,
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &fakeClient{
				response: tc.response,
			})
			c.now = func() time.Time { return time.Date(2024, 9, 7, 0, 0, 0, 0, time.UTC) }

			require.NoError(t, collectOnce(t, c))

			flags, ok := c.MetricStore().Read().StateSet("ups_status", nil)
			require.True(t, ok)
			wantFlags := make(map[string]bool)
			for _, flag := range statusFlags {
				wantFlags[flag] = slices.Contains(tc.wantFlags, flag)
			}
			assert.Equal(t, wantFlags, flags.States)

			want := make(map[string]float64)
			maps.Copy(want, tc.wantReadings)
			if tc.wantSelftest != "" {
				for _, code := range selftestResults {
					want["selftest_"+code] = 0
					if code == tc.wantSelftest {
						want["selftest_"+code] = 1
					}
				}
			}
			assert.Equal(t, want, measuredSeries(c))
		})
	}
}

// measuredSeries returns the series with a value, except the status flags.
func measuredSeries(c *Collector) map[string]float64 {
	series := make(map[string]float64)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
			if name != "ups_status" && !math.IsNaN(value) {
				series[name] = value
			}
		})
	return series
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

func newTestCollector(t *testing.T, client *fakeClient) *Collector {
	t.Helper()
	c := New()
	c.newClient = func(Config) apcupsdClient { return client }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// fakeClient answers every status request with the same response and error.
type fakeClient struct {
	response []byte
	err      error
	onStatus func()

	requests int
	closes   int
}

func (f *fakeClient) status() ([]byte, error) {
	f.requests++
	if f.onStatus != nil {
		f.onStatus()
	}
	return f.response, f.err
}

func (f *fakeClient) close() {
	f.closes++
}
