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

// healthyReport has one device of each kind, with all readings.
const healthyReport = `Smart Array P440ar in Slot 0
   Controller Status: OK
   Controller Temperature (C): 47
   Cache Board Present: True
   Cache Status: OK
   Cache Module Temperature (C): 41
   Battery/Capacitor Status: OK

   Array: A
      Interface Type: SATA
      Status: OK
      Array Type: Data

      Logical Drive: 1
         Status: OK
         Disk Name: /dev/sda
         Drive Type: Data

      physicaldrive 1I:1:1
         Status: OK
         Drive Type: Data Drive
         Interface Type: SATA
         Model: disk
         Current Temperature (C): 27
`

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), readFixture(t, "config.json"), readFixture(t, "config.yaml"))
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
	for name, tc := range map[string]struct {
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
			controllers: map[string]map[string]float64{
				"0": {
					"controller_temperature": 52,
					"cache_status_ok":        1, "cache_status_nok": 0,
					"cache_battery_status_ok": 1, "cache_battery_status_nok": 0,
				},
			},
			drives: map[string]float64{
				"0/A/1/2I:1:1": 34, "0/A/1/2I:1:2": 34,
				"0/A/1/2I:1:3": 28, "0/A/1/2I:1:4": 30,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeSsacli{
				report: readFixture(t, "ssacli-"+name+".txt"),
			}
			c := newTestCollector(cli)
			defer c.Cleanup(t.Context())

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			assert.Equal(t, 2, cli.calls)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			// In these reports all controllers have cache boards and all drives and arrays report OK.
			want := tc.controllers
			for _, values := range want {
				values["controller_status/ok"], values["controller_status/nok"] = 1, 0
				values["cache_presence_status/present"], values["cache_presence_status/not_present"] = 1, 0
			}
			for path, temp := range tc.drives {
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

func TestCollector_ControllerLabels(t *testing.T) {
	report := "Smart Array P440ar in Slot 0 (Embedded)\n\n" +
		"HPE Smart Array P408i-p SR Gen10 in Slot 1\n\n" +
		"HPE Smart Array P408i-p SR Gen10 in Slot 3\n"

	got := make(map[string]string) // models by slot
	for _, labels := range chartsOf(t, []byte(report)) {
		got[labels["slot"]] = labels["model"]
	}
	assert.Equal(t, map[string]string{
		"0": "P440ar",
		"1": "P408i-p SR Gen10",
		"3": "P408i-p SR Gen10",
	}, got)
}

// ssacli lists the logical drives of an array before its physical drives, which get the ID of the last logical drive.
func TestCollector_ArrayWithSeveralLogicalDrives(t *testing.T) {
	report := strings.Replace(
		healthyReport,
		"      Logical Drive: 1\n",
		"      Logical Drive: 1\n         Status: Failed\n\n"+
			"      Logical Drive: 2\n",
		1,
	)
	c := newTestCollector(&fakeSsacli{
		report: []byte(report),
	})
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	got := readings(c)
	assert.Equal(t, map[string]float64{"logical_drive_status/ok": 0, "logical_drive_status/nok": 1}, got["0/A/1"])
	assert.Equal(t, map[string]float64{"logical_drive_status/ok": 1, "logical_drive_status/nok": 0}, got["0/A/2"])
	assert.NotContains(t, got, "0/A/1/1I:1:1")
	assert.Contains(t, got, "0/A/2/1I:1:1")
}

func TestCollector_StatusAndTemperature(t *testing.T) {
	for name, tc := range map[string]struct {
		status           string
		temperature      string
		ok, nok, celsius float64
	}{
		"healthy":                        {status: "OK", temperature: "38.9", ok: 1, celsius: 38},
		"unhealthy":                      {status: "Failed", temperature: "-3.8", nok: 1, celsius: -3},
		"empty status and measured zero": {temperature: "0"},
	} {
		t.Run(name, func(t *testing.T) {
			report := strings.NewReplacer(
				// Without a status in the first report, the battery has no chart.
				"Capacitor Status: OK", "Capacitor Status: OK",
				"Status: OK", "Status: "+tc.status,
				"Temperature (C): 47", "Temperature (C): "+tc.temperature,
			).Replace(healthyReport)
			c := newTestCollector(&fakeSsacli{
				report: []byte(report),
			})
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			got := readings(c)
			assert.Equal(t, map[string]float64{
				"controller_status/ok": tc.ok, "controller_status/nok": tc.nok,
				"cache_presence_status/present": 1, "cache_presence_status/not_present": 0,
				"cache_status_ok": tc.ok, "cache_status_nok": tc.nok,
				"controller_temperature": tc.celsius, "cache_temperature": 41,
				"cache_battery_status_ok": 1, "cache_battery_status_nok": 0,
			}, got["0"])
			assert.Equal(t, map[string]float64{"array_status/ok": tc.ok, "array_status/nok": tc.nok}, got["0/A"])
			assert.Equal(t, map[string]float64{
				"logical_drive_status/ok": tc.ok, "logical_drive_status/nok": tc.nok,
			}, got["0/A/1"])
			assert.Equal(t, map[string]float64{
				"physical_drive_status/ok": tc.ok, "physical_drive_status/nok": tc.nok,
				"physical_drive_temperature": 27,
			}, got["0/A/1/1I:1:1"])
		})
	}
}

// A failed poll writes nothing and does not retire hardware.
func TestCollector_FailedReport(t *testing.T) {
	for name, tc := range map[string]struct {
		report  string
		err     error
		wantErr string
	}{
		"command fails": {
			err:     errors.New("command failed"),
			wantErr: "query controllers: command failed",
		},
		"empty": {
			wantErr: "parse the ssacli report: no controllers found",
		},
		"not a report": {
			report:  "unexpected output",
			wantErr: "parse the ssacli report: no controllers found",
		},
		"malformed controller": {
			report:  "Smart Array",
			wantErr: `parse the ssacli report: malformed controller line "Smart Array"`,
		},
		"controller without a slot": {
			report:  "Smart Array P212 (Embedded)",
			wantErr: `parse the ssacli report: malformed controller line "Smart Array P212 (Embedded)"`,
		},
		"malformed physical drive": {
			report:  "Smart Array P212 in Slot 5\n\n      physicaldrive\n",
			wantErr: `parse the ssacli report: malformed physical drive line "      physicaldrive"`,
		},
		"physical drive outside a logical drive": {
			report:  "Smart Array P212 in Slot 5\n\n      physicaldrive 1I:1:1\n",
			wantErr: "parse the ssacli report: physical drive 1I:1:1 has no logical drive",
		},
		"unassigned physical drive without a controller": {
			report:  "   Unassigned\n\n      physicaldrive 1I:1:1\n",
			wantErr: "parse the ssacli report: unassigned physical drive 1I:1:1 has no controller",
		},
		"unreadable after the first controller": {
			report:  "Smart Array P212 in Slot 5\n" + strings.Repeat("x", bufio.MaxScanTokenSize),
			wantErr: "parse the ssacli report: bufio.Scanner: token too long",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &fakeSsacli{
				report: []byte(tc.report),
				err:    tc.err,
			}
			require.EqualError(t, newTestCollector(cli).Check(t.Context()), tc.wantErr)

			cli.report, cli.err = []byte(healthyReport), nil
			c := newTestCollector(cli)
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)
			before := readings(c)

			cli.report, cli.err = []byte(tc.report), tc.err
			require.EqualError(t, abortedCollect(t.Context(), t, c), tc.wantErr)

			cli.report, cli.err = []byte(healthyReport), nil
			requireSameCharts(t, collecttest.CollectPlan(t, c, engine))
			assert.Equal(t, before, readings(c))
		})
	}
}

func TestCollector_Cancellation(t *testing.T) {
	for name, during := range map[string]bool{"before command": false, "during command": true} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cli := &fakeSsacli{
				report: readFixture(t, "ssacli-P400ar.txt"),
			}
			if during {
				cli.onCall = cancel
			} else {
				cancel()
			}
			c := newTestCollector(cli)
			require.ErrorIs(t, abortedCollect(ctx, t, c), context.Canceled)
			assert.Equal(t, during, cli.calls == 1)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

// abortedCollect runs a collection that must not be committed.
func abortedCollect(ctx context.Context, t *testing.T, c *Collector) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	return c.Collect(ctx)
}

// readings returns the values of the last successful collection by device path and metric. A path is the slot, array,
// logical drive, and location of the device, as far as it has them. The metric of a status has the state appended.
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

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func newTestCollector(cli *fakeSsacli) *Collector {
	c := New()
	c.cli = cli
	return c
}

type fakeSsacli struct {
	report []byte
	err    error
	calls  int
	onCall func()
}

func (f *fakeSsacli) showConfig() ([]byte, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall()
	}
	return f.report, f.err
}
