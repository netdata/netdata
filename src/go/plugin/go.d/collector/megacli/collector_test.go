// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package megacli

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	//go:embed testdata/config.json
	dataConfigJSON []byte
	//go:embed testdata/config.yaml
	dataConfigYAML []byte
	//go:embed testdata/mega-phys-drives-info.txt
	dataAdapters []byte
	//go:embed testdata/mega-phys-drives-info-no-drives.txt
	dataAdaptersNoDrives []byte
	//go:embed testdata/mega-bbu-info-old.txt
	dataBBUOld []byte
	//go:embed testdata/mega-bbu-info-recent.txt
	dataBBURecent []byte
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	// Only Windows looks for the binary in Init.
	collecttest.InstallFakeExecutable(t, "megacli")
	require.NoError(t, New().Init(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())

	c = newTestCollector(&fakeMegaCLI{
		adapters: dataAdapters,
	})
	require.NoError(t, collectCycle(t.Context(), t, c))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		cli     fakeMegaCLI
		wantErr string
	}{
		"drives and BBU": {
			cli: fakeMegaCLI{
				adapters: dataAdapters,
				bbus:     dataBBURecent,
			},
		},
		"drives only": {
			cli: fakeMegaCLI{
				adapters: dataAdapters,
			},
		},
		"BBU only": {
			cli: fakeMegaCLI{
				adapters: dataAdaptersNoDrives,
				bbus:     dataBBURecent,
			},
		},
		"drives that nothing identifies": {
			cli: fakeMegaCLI{
				adapters: []byte("Adapter #0\nState: Offline\nPD: 0 Information\n"),
			},
		},
		"failed BBU query": {
			cli: fakeMegaCLI{
				adapters: dataAdapters,
				bbusErr:  errors.New("BBU query failed"),
			},
		},
		"failed adapter query": {
			cli: fakeMegaCLI{
				adaptersErr: errors.New("adapter query failed"),
			},
			wantErr: "query adapters and physical drives: adapter query failed",
		},
		"no adapters": {
			cli: fakeMegaCLI{
				adapters: []byte("\nExit Code: 0x00\n"),
				bbus:     dataBBURecent,
			},
			wantErr: "MegaCLI reported no adapters",
		},
		"no drives and no BBU": {
			cli: fakeMegaCLI{
				adapters: dataAdaptersNoDrives,
			},
			wantErr: "MegaCLI reported no physical drives and no BBU readings",
		},
		"no drives and a BBU without readings": {
			cli: fakeMegaCLI{
				adapters: dataAdaptersNoDrives,
				bbus:     []byte("BBU status for Adapter: 0\nTemperature: N/A\n"),
			},
			wantErr: "MegaCLI reported no physical drives and no BBU readings",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.cli)
			err := c.Check(t.Context())
			if tc.wantErr != "" {
				require.EqualError(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, deviceReadings(c), "Check must not publish readings")
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	withHealthyDrives := func(readings map[string]float64) map[string]map[string]float64 {
		devices := map[string]map[string]float64{
			"0": readings,
		}
		for _, wwn := range []string{
			"5002538c4002e713", "5002538c00019b96", "5002538c4002e707", "5002538c4002e70f",
			"5002538c4002e712", "5002538c4002e6e9", "5002538c4002da83", "5002538c4002dade",
		} {
			devices[wwn] = map[string]float64{
				"phys_drive_media_errors":        0,
				"phys_drive_predictive_failures": 0,
			}
		}
		return devices
	}

	for name, tc := range map[string]struct {
		cli  fakeMegaCLI
		want map[string]map[string]float64
	}{
		"drives and a recent BBU": {
			cli: fakeMegaCLI{
				adapters: dataAdapters,
				bbus:     dataBBURecent,
			},
			want: withHealthyDrives(map[string]float64{
				"adapter_health_optimal":            1,
				"adapter_health_degraded":           0,
				"adapter_health_partially_degraded": 0,
				"adapter_health_failed":             0,
				"bbu_temperature":                   33,
				"bbu_charge":                        71,
				"bbu_recharge_cycles":               4,
				"bbu_capacity_degradation":          10,
			}),
		},
		"drives and an old BBU": {
			cli: fakeMegaCLI{
				adapters: dataAdapters,
				bbus:     dataBBUOld,
			},
			want: withHealthyDrives(map[string]float64{
				"adapter_health_optimal":            1,
				"adapter_health_degraded":           0,
				"adapter_health_partially_degraded": 0,
				"adapter_health_failed":             0,
				"bbu_temperature":                   31,
				"bbu_charge":                        100,
				"bbu_recharge_cycles":               61,
				"bbu_capacity_degradation":          17,
			}),
		},
		"BBU only": {
			cli: fakeMegaCLI{
				adapters: dataAdaptersNoDrives,
				bbus:     dataBBURecent,
			},
			want: map[string]map[string]float64{
				"0": {
					"bbu_temperature":          33,
					"bbu_charge":               71,
					"bbu_recharge_cycles":      4,
					"bbu_capacity_degradation": 10,
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.cli)
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, tc.want, deviceReadings(c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_AdapterState(t *testing.T) {
	for name, tc := range map[string]struct {
		states []string // of the virtual drives
		want   []string // dimensions with a value other than zero
	}{
		"optimal": {
			states: []string{"Optimal"},
			want:   []string{"optimal"},
		},
		"degraded": {
			states: []string{"Degraded"},
			want:   []string{"degraded"},
		},
		"partially degraded": {
			states: []string{"Partially Degraded"},
			want:   []string{"partially_degraded"},
		},
		"failed": {
			states: []string{"Failed"},
			want:   []string{"failed"},
		},
		"offline": {
			states: []string{"Offline"},
			want:   []string{"failed"},
		},
		"unknown state": {
			states: []string{"Something New"},
		},
		"no state": {},
		"all optimal": {
			states: []string{"Optimal", "Optimal"},
			want:   []string{"optimal"},
		},
		"optimal and unknown": {
			states: []string{"Optimal", "Something New"},
		},
		"optimal and partially degraded": {
			states: []string{"Optimal", "Partially Degraded"},
			want:   []string{"partially_degraded"},
		},
		"unknown and partially degraded": {
			states: []string{"Something New", "Partially Degraded"},
			want:   []string{"partially_degraded"},
		},
		"partially degraded and degraded": {
			states: []string{"Partially Degraded", "Degraded"},
			want:   []string{"degraded"},
		},
		"degraded and offline": {
			states: []string{"Degraded", "Offline"},
			want:   []string{"failed"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for range 2 {
				var report strings.Builder
				report.WriteString("Adapter #1\n")
				for _, state := range tc.states {
					report.WriteString("State               : " + state + "\n")
				}
				report.WriteString("PD: 0 Information\nWWN: disk1\n")

				c := newTestCollector(&fakeMegaCLI{
					adapters: []byte(report.String()),
				})
				states := chartValues(collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)))["megacli.adapter_health_state"]
				require.NotEmpty(t, states)
				var active []string
				for state, value := range states {
					if value != 0 {
						active = append(active, state)
					}
				}
				assert.Equal(t, tc.want, active, "virtual drives: %v", tc.states)

				// The order of the virtual drives must not matter.
				slices.Reverse(tc.states)
			}
		})
	}
}

// MegaCLI restarts the PD numbers for every span and virtual drive, and lists a physical drive once
// for each virtual drive of its disk group.
func TestCollector_SeveralVirtualDrives(t *testing.T) {
	c := newTestCollector(&fakeMegaCLI{
		adapters: []byte(`Adapter #0

Number of Virtual Disks: 3
Virtual Drive: 0 (Target Id: 0)
State               : Degraded
Number of Spans: 2
Span: 0 - Number of PDs: 2

PD: 0 Information
WWN: disk1
Media Error Count: 1

PD: 1 Information
WWN: disk2
Media Error Count: 2

Span: 1 - Number of PDs: 2

PD: 0 Information
WWN: disk3
Media Error Count: 3

PD: 1 Information
WWN: disk4
Media Error Count: 4

Virtual Drive: 1 (Target Id: 1)
State               : Partially Degraded
Number of Spans: 1
Span: 0 - Number of PDs: 2

PD: 0 Information
WWN: disk5
Media Error Count: 5

PD: 1 Information
WWN: disk6
Media Error Count: 6

Virtual Drive: 2 (Target Id: 2)
State               : Optimal
Number of Spans: 1
Span: 0 - Number of PDs: 2

PD: 0 Information
WWN: disk5
Media Error Count: 5

PD: 1 Information
WWN: disk6
Media Error Count: 6

Exit Code: 0x00
`),
	})
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	mediaErrors := make(map[string]float64) // by WWN
	for id, readings := range deviceReadings(c) {
		if value, ok := readings["phys_drive_media_errors"]; ok {
			mediaErrors[id] = value
		}
	}
	assert.Equal(t, map[string]float64{
		"disk1": 1,
		"disk2": 2,
		"disk3": 3,
		"disk4": 4,
		"disk5": 5,
		"disk6": 6,
	}, mediaErrors)
	assert.Equal(t, map[string]float64{
		"optimal":            0,
		"degraded":           1,
		"partially_degraded": 0,
		"failed":             0,
	}, chartValues(plan)["megacli.adapter_health_state"])
}

// Old MegaCLI versions have no WWN line or leave it empty. The place of a drive identifies it then.
func TestCollector_DrivesWithoutWWN(t *testing.T) {
	c := newTestCollector(&fakeMegaCLI{
		adapters: []byte(`Adapter #0

Virtual Disk: 0 (Target Id: 0)
State: Optimal
Span: 0 - Number of PDs: 3

PD: 0 Information
Enclosure Device ID: 32
Slot Number: 0
Media Error Count: 1

PD: 1 Information
Enclosure Device ID: 32
Slot Number: 1
WWN:
Media Error Count: 2

PD: 2 Information
Enclosure Device ID: 33
Slot Number: 0
Media Error Count: 3

Virtual Disk: 1 (Target Id: 1)
State: Optimal
Span: 0 - Number of PDs: 2

PD: 0 Information
Enclosure Device ID: 32
Slot Number: 0
Media Error Count: 1

PD: 1 Information

Adapter #1

Virtual Disk: 0 (Target Id: 0)
State: Optimal
Span: 0 - Number of PDs: 3

PD: 0 Information
Enclosure Device ID: 32
Slot Number: 0
Media Error Count: 4

PD: 1 Information
Enclosure Device ID: N/A
Slot Number: 0
Media Error Count: 5

PD: 2 Information
Enclosure Device ID: 32
Slot Number: 1
WWN: disk1
Media Error Count: 6

Exit Code: 0x00
`),
	})

	type identity struct{ adapter, enclosure, slot, wwn string }
	drives := make(map[string]identity) // by ID of the media errors chart
	mediaErrors := make(map[identity]int64)
	for _, action := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Meta.Context == "megacli.phys_drive_media_errors" {
				drives[a.ChartID] = identity{
					adapter:   a.Labels["adapter_number"],
					enclosure: a.Labels["enclosure_number"],
					slot:      a.Labels["slot_number"],
					wwn:       a.Labels["wwn"],
				}
			}
		case chartengine.UpdateChartAction:
			if drive, ok := drives[a.ChartID]; ok {
				require.Len(t, a.Values, 1)
				require.NotContains(t, mediaErrors, drive)
				mediaErrors[drive] = a.Values[0].Int64
			}
		}
	}
	assert.Equal(t, map[identity]int64{
		{adapter: "0", enclosure: "32", slot: "0"}:  1,
		{adapter: "0", enclosure: "32", slot: "1"}:  2,
		{adapter: "0", enclosure: "33", slot: "0"}:  3,
		{adapter: "1", enclosure: "32", slot: "0"}:  4,
		{adapter: "1", enclosure: "N/A", slot: "0"}: 5,
		{adapter: "1", slot: "1", wwn: "disk1"}:     6,
	}, mediaErrors)
}

func TestCollector_MissingReadings(t *testing.T) {
	cli := &fakeMegaCLI{
		adapters: adapterReport(1),
		bbus:     bbuReport(1),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))

	cli.adapters = bytes.ReplaceAll(cli.adapters, []byte("Media Error Count: 3"), []byte("Media Error Count: N/A"))
	cli.bbus = []byte("BBU status for Adapter: 1\nTemperature: 33 C\n")
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, map[string]map[string]float64{
		"1": {
			"adapter_health_optimal":            1,
			"adapter_health_degraded":           0,
			"adapter_health_partially_degraded": 0,
			"adapter_health_failed":             0,
			"bbu_temperature":                   33,
			"bbu_charge":                        gap,
			"bbu_recharge_cycles":               gap,
			"bbu_capacity_degradation":          gap,
		},
		"disk1": {
			"phys_drive_media_errors":        gap,
			"phys_drive_predictive_failures": 7,
		},
	}, deviceReadings(c))
}

// The first report of a BBU decides whether it has the capacity degradation chart.
func TestCollector_CapacityUnknownAtDetection(t *testing.T) {
	cli := &fakeMegaCLI{
		adapters: dataAdaptersNoDrives,
		bbus:     bytes.ReplaceAll(dataBBURecent, []byte("1530 mAh"), []byte("0 mAh")),
	}
	c := newTestCollector(cli)
	require.NoError(t, c.Check(t.Context()))

	cli.bbus = dataBBURecent
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, map[string]map[string]float64{
		"0": {
			"bbu_temperature":     33,
			"bbu_charge":          71,
			"bbu_recharge_cycles": 4,
		},
	}, deviceReadings(c))
}

func TestCollector_FailedBBUQuery(t *testing.T) {
	cli := &fakeMegaCLI{
		adapters: dataAdapters,
		bbus:     dataBBURecent,
	}
	c := newTestCollector(cli)
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, 71.0, deviceReadings(c)["0"]["bbu_charge"])

	cli.bbusErr = errors.New("BBU query failed")
	require.NoError(t, collectCycle(t.Context(), t, c))
	cli.bbusErr = nil
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, 2, cli.bbuQueries, "a failed BBU query must not be repeated")
	assert.Equal(t, gap, deviceReadings(c)["0"]["bbu_charge"])
	assert.Equal(t, 1.0, deviceReadings(c)["0"]["adapter_health_optimal"])
}

func TestCollector_FailedAdapterQuery(t *testing.T) {
	cli := &fakeMegaCLI{
		adapters: dataAdapters,
		bbus:     dataBBURecent,
	}
	c := newTestCollector(cli)
	require.NoError(t, collectCycle(t.Context(), t, c))

	cli.adaptersErr = errors.New("adapter query failed")
	require.ErrorIs(t, collectCycle(t.Context(), t, c), cli.adaptersErr)
	assert.Equal(t, 1, cli.bbuQueries)

	cli.adaptersErr = nil
	cli.bbus = dataBBUOld
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, 100.0, deviceReadings(c)["0"]["bbu_charge"])
}

func TestCollector_Cancellation(t *testing.T) {
	for name, tc := range map[string]struct {
		cancelOn       string
		queryErr       error
		wantBBUQueries int
	}{
		"before the queries": {
			cancelOn: "start",
		},
		"during the adapter query": {
			cancelOn: "adapters",
		},
		"during the BBU query": {
			cancelOn:       "bbus",
			wantBBUQueries: 1,
		},
		// It must not count as a failed query, which would end the BBU queries.
		"during the BBU query, which fails": {
			cancelOn:       "bbus",
			queryErr:       context.Canceled,
			wantBBUQueries: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cli := &fakeMegaCLI{
				adapters: dataAdapters,
				bbus:     dataBBURecent,
				bbusErr:  tc.queryErr,
			}
			switch tc.cancelOn {
			case "start":
				cancel()
			case "adapters":
				cli.onAdapterQuery = cancel
			case "bbus":
				cli.onBBUQuery = cancel
			}
			c := newTestCollector(cli)
			require.ErrorIs(t, collectCycle(ctx, t, c), context.Canceled)
			assert.Equal(t, tc.wantBBUQueries, cli.bbuQueries)
			assert.Equal(t, tc.cancelOn != "start", cli.adapterQueries == 1)

			cli.bbusErr = nil
			require.NoError(t, collectCycle(t.Context(), t, c))
			assert.Equal(t, 71.0, deviceReadings(c)["0"]["bbu_charge"])
		})
	}
}

func newTestCollector(cli *fakeMegaCLI) *Collector {
	c := New()
	c.cli = cli
	return c
}

func collectCycle(ctx context.Context, t *testing.T, c *Collector) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// gap stands for NaN, which is not equal to itself.
const gap = -1.0

// deviceReadings returns the published readings by WWN for drives and by adapter number for
// adapters and BBUs.
func deviceReadings(c *Collector) map[string]map[string]float64 {
	devices := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(
		func(name string, labels metrix.LabelView, value float64) {
			id, ok := labels.Get("wwn")
			if !ok {
				id, _ = labels.Get("adapter_number")
			}
			if devices[id] == nil {
				devices[id] = make(map[string]float64)
			}
			if math.IsNaN(value) {
				value = gap
			}
			devices[id][name] = value
		})
	return devices
}

type fakeMegaCLI struct {
	adapters, bbus             []byte
	adaptersErr, bbusErr       error
	onAdapterQuery, onBBUQuery func()
	adapterQueries, bbuQueries int
}

func (f *fakeMegaCLI) listAdapters() ([]byte, error) {
	f.adapterQueries++
	if f.onAdapterQuery != nil {
		f.onAdapterQuery()
	}
	return f.adapters, f.adaptersErr
}

func (f *fakeMegaCLI) listBBUs() ([]byte, error) {
	f.bbuQueries++
	if f.onBBUQuery != nil {
		f.onBBUQuery()
	}
	return f.bbus, f.bbusErr
}
