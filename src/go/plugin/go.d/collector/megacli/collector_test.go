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
	//go:embed testdata/mega-bbu-info-old.txt
	dataBBUInfoOld []byte
	//go:embed testdata/mega-bbu-info-recent.txt
	dataBBUInfoRecent []byte
	//go:embed testdata/mega-phys-drives-info.txt
	dataPhysDrivesInfo []byte
	//go:embed testdata/mega-phys-drives-info-no-drives.txt
	dataPhysDrivesInfoNoDrives []byte
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	// Windows resolves the binary during Init. Other platforms run through ndsudo.
	collecttest.InstallFakeExecutable(t, "megacli")
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.exec = &mockMegaCli{drives: dataPhysDrivesInfo}
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c = New()
	c.exec = &mockMegaCli{drives: dataPhysDrivesInfo}
	require.NoError(t, collectCycle(t, c))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, test := range map[string]struct {
		exec    mockMegaCli
		wantErr bool
	}{
		"drives only":  {exec: mockMegaCli{drives: dataPhysDrivesInfo}},
		"battery only": {exec: mockMegaCli{drives: dataPhysDrivesInfoNoDrives, bbu: dataBBUInfoRecent}},
		"old battery":  {exec: mockMegaCli{drives: dataPhysDrivesInfo, bbu: dataBBUInfoOld}},
		"absolute charge only": {exec: mockMegaCli{
			drives: dataPhysDrivesInfoNoDrives,
			bbu:    []byte("BBU status for Adapter: 0\nBBU Capacity Info for Adapter: 0\nAbsolute State of charge: 0 %"),
		}},
		"command failure":   {exec: mockMegaCli{driveErr: errors.New("disk command failed")}, wantErr: true},
		"unexpected output": {exec: mockMegaCli{drives: []byte("not MegaCLI"), bbu: dataBBUInfoRecent}, wantErr: true},
		"empty output":      {wantErr: true},
		"no measurements":   {exec: mockMegaCli{drives: dataPhysDrivesInfoNoDrives}, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &test.exec
			err := c.Check(t.Context())
			if test.wantErr {
				require.Error(t, err)
				require.Error(t, collectCycle(t, c))
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, test := range map[string]struct {
		drives, bbu []byte
		wantBBU     map[string]float64
	}{
		"recent battery": {
			drives: dataPhysDrivesInfo,
			bbu:    dataBBUInfoRecent,
			wantBBU: map[string]float64{
				"bbu_charge": 71, "bbu_recharge_cycles": 4, "bbu_capacity_degradation": 10, "bbu_temperature": 33,
			},
		},
		"old battery": {
			drives: dataPhysDrivesInfo,
			bbu:    dataBBUInfoOld,
			wantBBU: map[string]float64{
				"bbu_charge": 100, "bbu_recharge_cycles": 61, "bbu_capacity_degradation": 17, "bbu_temperature": 31,
			},
		},
		"disconnected drives": {
			drives: dataPhysDrivesInfoNoDrives,
			bbu:    dataBBUInfoRecent,
			wantBBU: map[string]float64{
				"bbu_charge": 71, "bbu_recharge_cycles": 4, "bbu_capacity_degradation": 10, "bbu_temperature": 33,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &mockMegaCli{drives: test.drives, bbu: test.bbu}
			require.NoError(t, collectCycle(t, c))
			want := map[string]map[string]float64{"0": test.wantBBU}
			if bytes.Equal(test.drives, dataPhysDrivesInfo) {
				want["0"]["adapter_health_optimal"] = 1
				want["0"]["adapter_health_degraded"] = 0
				want["0"]["adapter_health_partially_degraded"] = 0
				want["0"]["adapter_health_failed"] = 0
				for _, wwn := range []string{
					"5002538c4002e713", "5002538c00019b96", "5002538c4002e707", "5002538c4002e70f",
					"5002538c4002e712", "5002538c4002e6e9", "5002538c4002da83", "5002538c4002dade",
				} {
					want[wwn] = map[string]float64{"phys_drive_media_errors": 0, "phys_drive_predictive_failures": 0}
				}
			}
			assert.Equal(t, want, readingsByDevice(c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_AdapterStatesAndDriveTotals(t *testing.T) {
	exec := &mockMegaCli{}
	c := New()
	c.exec = exec
	for state, want := range map[string][]float64{
		"Optimal":            {1, 0, 0, 0},
		"Degraded":           {0, 1, 0, 0},
		"Partially Degraded": {0, 0, 1, 0},
		"Failed":             {0, 0, 0, 1},
		"Unknown":            {0, 0, 0, 0},
	} {
		t.Run(state, func(t *testing.T) {
			exec.drives = []byte("Adapter #1\nState: " + state + "\nPD: 0 Information\nWWN: disk1\n" +
				"Media Error Count: 3\nPredictive Failure Count: 7\n")
			require.NoError(t, collectCycle(t, c))
			assert.Equal(t, map[string]map[string]float64{
				"1": {
					"adapter_health_optimal": want[0], "adapter_health_degraded": want[1],
					"adapter_health_partially_degraded": want[2], "adapter_health_failed": want[3],
				},
				"disk1": {"phys_drive_media_errors": 3, "phys_drive_predictive_failures": 7},
			}, readingsByDevice(c))
		})
	}
}

func TestCollector_OptionalBatteryFailure(t *testing.T) {
	exec := &mockMegaCli{drives: dataPhysDrivesInfo}
	c := New()
	c.exec = exec
	require.NoError(t, c.Check(t.Context())) // No battery yet.
	exec.bbu = dataBBUInfoRecent
	require.NoError(t, collectCycle(t, c))
	assert.Equal(t, 71.0, readingsByDevice(c)["0"]["bbu_charge"])

	exec.bbuErr = errors.New("battery command failed")
	require.NoError(t, collectCycle(t, c))
	exec.bbuErr = nil
	require.NoError(t, collectCycle(t, c))
	assert.Equal(t, 3, exec.bbuCalls)
	got := readingsByDevice(c)["0"]
	assert.True(t, math.IsNaN(got["bbu_charge"]))
	assert.Equal(t, 1.0, got["adapter_health_optimal"])
}

func TestCollector_BatteryCapabilityAtDetection(t *testing.T) {
	exec := &mockMegaCli{
		drives: dataPhysDrivesInfoNoDrives,
		bbu:    bytes.ReplaceAll(dataBBUInfoRecent, []byte("1530 mAh"), []byte("0 mAh")),
	}
	c := New()
	c.exec = exec
	require.NoError(t, c.Check(t.Context()))
	exec.bbu = dataBBUInfoRecent
	require.NoError(t, collectCycle(t, c))
	assert.NotContains(t, readingsByDevice(c)["0"], "bbu_capacity_degradation")
}

func TestCollector_AbortAndRecover(t *testing.T) {
	exec := &mockMegaCli{drives: dataPhysDrivesInfo, bbu: dataBBUInfoRecent}
	c := New()
	c.exec = exec
	require.NoError(t, collectCycle(t, c))
	before := c.MetricStore().Read().CollectMeta()
	exec.driveErr = errors.New("disk command failed")
	require.ErrorIs(t, collectCycle(t, c), exec.driveErr)
	assert.Equal(t, 1, exec.bbuCalls)
	assert.Equal(t, before.LastSuccessSeq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	exec.driveErr = nil
	exec.bbu = dataBBUInfoOld
	require.NoError(t, collectCycle(t, c))
	assert.Equal(t, 100.0, readingsByDevice(c)["0"]["bbu_charge"])
}

func TestCollector_CancellationDuringBatteryCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	exec := &mockMegaCli{drives: dataPhysDrivesInfo, bbuErr: context.Canceled, onBBU: cancel}
	c := New()
	c.exec = exec
	require.ErrorIs(t, collectCycleContext(t, c, ctx), context.Canceled)
	exec.onBBU = nil
	exec.bbuErr = nil
	exec.bbu = dataBBUInfoRecent
	require.NoError(t, collectCycle(t, c))
	assert.Equal(t, 71.0, readingsByDevice(c)["0"]["bbu_charge"])
}

func collectCycle(t *testing.T, c *Collector) error {
	t.Helper()
	return collectCycleContext(t, c, t.Context())
}

func collectCycleContext(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func readingsByDevice(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		id, ok := labels.Get("wwn")
		if !ok {
			id, _ = labels.Get("adapter_number")
		}
		if out[id] == nil {
			out[id] = make(map[string]float64)
		}
		out[id][name] = value
	})
	return out
}

type mockMegaCli struct {
	drives, bbu      []byte
	driveErr, bbuErr error
	bbuCalls         int
	onBBU            func()
}

func (m *mockMegaCli) physDrivesInfo() ([]byte, error) {
	return m.drives, m.driveErr
}

func (m *mockMegaCli) bbuInfo() ([]byte, error) {
	m.bbuCalls++
	if m.onBBU != nil {
		m.onBBU()
	}
	return m.bbu, m.bbuErr
}
