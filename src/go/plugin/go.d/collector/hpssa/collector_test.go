// SPDX-License-Identifier: GPL-3.0-or-later

package hpssa

import (
	"bufio"
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), fixture(t, "config.json"), fixture(t, "config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	// Windows resolves ssacli at initialization. Other platforms use ndsudo.
	collecttest.InstallFakeExecutable(t, "ssacli")
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	for name, test := range map[string]struct {
		controllers map[string]map[string]float64
		// Slot, array, logical drive and physical location as reported by ssacli.
		drives map[string]float64
	}{
		"P212_P410i": {
			controllers: map[string]map[string]float64{
				"5": {"cache_status_ok": 1, "cache_status_nok": 0},
				"0": {"cache_status_ok": 1, "cache_status_nok": 0},
			},
			drives: map[string]float64{
				"5/A/1/2E:1:1": 33, "5/A/1/2E:1:2": 34, "5/A/1/2E:1:3": 35,
				"5/A/1/2E:1:4": 35, "5/A/1/2E:1:5": 34, "5/A/1/2E:1:6": 33,
				"5/na/na/2E:1:7": 30, "5/na/na/2E:1:8": 33, "5/na/na/2E:1:9": 30,
				"5/na/na/2E:1:10": 35, "5/na/na/2E:1:11": 34, "5/na/na/2E:1:12": 31,
				"0/A/1/2I:1:5": 38, "0/A/1/2I:1:6": 36,
				"0/B/2/1I:1:1": 37, "0/B/2/1I:1:2": 37, "0/B/2/1I:1:3": 43, "0/B/2/1I:1:4": 44,
			},
		},
		"P400ar": {
			controllers: map[string]map[string]float64{
				"0": {
					"controller_temperature": 47, "cache_temperature": 41,
					"cache_status_ok": 1, "cache_status_nok": 0,
					"cache_battery_status_ok": 1, "cache_battery_status_nok": 0,
				},
			},
			drives: map[string]float64{
				"0/A/1/1I:1:1": 27, "0/A/1/1I:1:2": 28, "0/A/1/1I:1:3": 27,
				"0/A/1/2I:1:5": 26, "0/A/1/2I:1:6": 28, "0/A/1/2I:1:7": 27,
				"0/B/2/1I:1:4": 30, "0/B/2/2I:1:8": 29,
			},
		},
		"P400i-unassigned": {
			controllers: map[string]map[string]float64{
				"0": {
					"cache_status_ok": 0, "cache_status_nok": 1,
					"cache_battery_status_ok": 0, "cache_battery_status_nok": 1,
				},
			},
			drives: map[string]float64{
				"0/A/1/1I:1:3": 23, "0/A/1/1I:1:4": 23,
				"0/na/na/1I:1:1": 28, "0/na/na/1I:1:2": 28,
			},
		},
		"P408i-a": {
			// The HPE-prefixed header has historically used the model token as the slot label.
			controllers: map[string]map[string]float64{
				"P408i-a": {
					"controller_temperature": 52,
					"cache_status_ok":        1, "cache_status_nok": 0,
					"cache_battery_status_ok": 1, "cache_battery_status_nok": 0,
				},
			},
			drives: map[string]float64{
				"P408i-a/A/1/2I:1:1": 34, "P408i-a/A/1/2I:1:2": 34,
				"P408i-a/A/1/2I:1:3": 28, "P408i-a/A/1/2I:1:4": 30,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeCLI{
				data: fixture(t, "ssacli-"+name+".txt"),
			}
			c := newTestCollector(cli)
			defer c.Cleanup(t.Context())

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			assert.Equal(t, 2, cli.calls)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			// In these reports all controllers have cache boards and all drives and arrays report OK.
			want := test.controllers
			for _, values := range want {
				values["controller_status/ok"], values["controller_status/nok"] = 1, 0
				values["cache_presence_status/present"], values["cache_presence_status/not_present"] = 1, 0
			}
			for path, temp := range test.drives {
				want[path] = map[string]float64{
					"physical_drive_status/ok": 1, "physical_drive_status/nok": 0, "physical_drive_temperature": temp,
				}
				parts := strings.Split(path, "/")
				if parts[1] != "na" {
					want[strings.Join(parts[:2], "/")] = map[string]float64{"array_status/ok": 1, "array_status/nok": 0}
					want[strings.Join(parts[:3], "/")] = map[string]float64{
						"logical_drive_status/ok":  1,
						"logical_drive_status/nok": 0,
					}
				}
			}
			assert.Equal(t, want, readings(c))
		})
	}
}

func TestCollector_StatusAndTemperature(t *testing.T) {
	for name, test := range map[string]struct {
		status           string
		temperature      string
		ok, nok, celsius float64
	}{
		"healthy":                        {status: "OK", temperature: "38.9", ok: 1, celsius: 38},
		"unhealthy":                      {status: "Failed", temperature: "-3.8", nok: 1, celsius: -3},
		"empty status and measured zero": {temperature: "0"},
	} {
		t.Run(name, func(t *testing.T) {
			data := strings.NewReplacer(
				"Controller Status: OK", "Controller Status: "+test.status,
				"Cache Status: OK", "Cache Status: "+test.status,
				"         Status: OK", "         Status: "+test.status,
				"Temperature (C): 47", "Temperature (C): "+test.temperature,
			).Replace(fullReport)
			c := newTestCollector(&fakeCLI{
				data: []byte(data),
			})
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			got := readings(c)
			assert.Equal(t, map[string]float64{
				"controller_status/ok": test.ok, "controller_status/nok": test.nok,
				"cache_presence_status/present": 1, "cache_presence_status/not_present": 0,
				"cache_status_ok": test.ok, "cache_status_nok": test.nok,
				"controller_temperature": test.celsius, "cache_temperature": 41,
				"cache_battery_status_ok": 1, "cache_battery_status_nok": 0,
			}, got["0"])
			assert.Equal(t, map[string]float64{
				"physical_drive_status/ok": test.ok, "physical_drive_status/nok": test.nok,
				"physical_drive_temperature": 27,
			}, got["0/A/1/1I:1:1"])
		})
	}
}

func TestCollector_FailedReport(t *testing.T) {
	for name, test := range map[string]struct {
		report    string
		err       error
		wantError string
	}{
		"command failure": {err: errors.New("command failed"), wantError: "command failed"},
		"empty":           {wantError: "no controllers"},
		"unexpected":      {report: "unexpected output", wantError: "no controllers"},
		"bad header":      {report: "Smart Array", wantError: "malformed Smart Array"},
		"truncated inventory": {
			report:    "Smart Array P212 in Slot 5\n" + strings.Repeat("x", bufio.MaxScanTokenSize),
			wantError: "scan",
		},
		"partial report": {
			report:    "Smart Array P212 in Slot 5\n\n      physicaldrive 1I:1:1\n",
			wantError: "logical device is nil",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeCLI{
				data: []byte(test.report),
				err:  test.err,
			}
			require.ErrorContains(t, newTestCollector(cli).Check(t.Context()), test.wantError)

			good := fixture(t, "ssacli-P400ar.txt")
			cli.data, cli.err = good, nil
			c := newTestCollector(cli)
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)
			previous := readings(c)

			cli.data, cli.err = []byte(test.report), test.err
			require.ErrorContains(t, failedCycle(t, c, t.Context()), test.wantError)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Equal(t, uint64(1), meta.LastSuccessSeq)

			cli.data, cli.err = good, nil
			collecttest.CollectPlan(t, c, engine)
			assert.Equal(t, previous, readings(c))
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	for name, during := range map[string]bool{"before command": false, "during command": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cli := &fakeCLI{
				data: fixture(t, "ssacli-P400ar.txt"),
			}
			if during {
				cli.onCall = cancel
			} else {
				cancel()
			}
			c := newTestCollector(cli)
			require.ErrorIs(t, failedCycle(t, c, ctx), context.Canceled)
			assert.Equal(t, during, cli.calls == 1)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func failedCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	return c.Collect(ctx)
}

func readings(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		path, _ := labels.Get("slot")
		for _, key := range []string{"array_id", "logical_drive_id", "location"} {
			if id, ok := labels.Get(key); ok {
				path += "/" + id
			}
		}
		if state, ok := labels.Get(name); ok {
			name += "/" + state
		}
		if out[path] == nil {
			out[path] = make(map[string]float64)
		}
		out[path][name] = value
	})
	return out
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func newTestCollector(cli *fakeCLI) *Collector {
	c := New()
	c.exec = cli
	return c
}

type fakeCLI struct {
	data   []byte
	err    error
	calls  int
	onCall func()
}

func (f *fakeCLI) controllersInfo() ([]byte, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall()
	}
	return f.data, f.err
}
