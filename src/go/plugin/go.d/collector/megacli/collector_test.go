// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"math"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
		line string
		want string
	}{
		"optimal":            {line: "State               : Optimal", want: "adapter_health_optimal"},
		"degraded":           {line: "State               : Degraded", want: "adapter_health_degraded"},
		"partially degraded": {line: "State               : Partially Degraded", want: "adapter_health_partially_degraded"},
		"failed":             {line: "State               : Failed", want: "adapter_health_failed"},
		"unknown state":      {line: "State               : Offline"},
		"no state":           {},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&fakeMegaCLI{
				adapters: []byte("Adapter #1\n" + tc.line + "\nPD: 0 Information\nWWN: disk1\n"),
			})
			require.NoError(t, collectCycle(t.Context(), t, c))

			want := map[string]float64{
				"adapter_health_optimal":            0,
				"adapter_health_degraded":           0,
				"adapter_health_partially_degraded": 0,
				"adapter_health_failed":             0,
			}
			if tc.want != "" {
				want[tc.want] = 1
			}
			assert.Equal(t, want, deviceReadings(c)["1"])
		})
	}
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

// A cancelled BBU query is not a failed one: the next collection repeats it.
func TestCollector_CancelledBBUQuery(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli := &fakeMegaCLI{
		adapters:   dataAdapters,
		bbusErr:    context.Canceled,
		onBBUQuery: cancel,
	}
	c := newTestCollector(cli)
	require.ErrorIs(t, collectCycle(ctx, t, c), context.Canceled)

	cli.bbus, cli.bbusErr = dataBBURecent, nil
	require.NoError(t, collectCycle(t.Context(), t, c))
	assert.Equal(t, 71.0, deviceReadings(c)["0"]["bbu_charge"])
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
	adapters, bbus       []byte
	adaptersErr, bbusErr error
	onBBUQuery           func()
	bbuQueries           int
}

func (f *fakeMegaCLI) listAdapters() ([]byte, error) {
	return f.adapters, f.adaptersErr
}

func (f *fakeMegaCLI) listBBUs() ([]byte, error) {
	f.bbuQueries++
	if f.onBBUQuery != nil {
		f.onBBUQuery()
	}
	return f.bbus, f.bbusErr
}
