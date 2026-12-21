// SPDX-License-Identifier: GPL-3.0-or-later

package ethtool

import (
	"context"
	"errors"
	"math"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_Configuration(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), fixture(t, "config.json"), fixture(t, "config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.ErrorContains(t, c.Init(t.Context()), "no optic interfaces specified")
	c.Cleanup(t.Context())

	c.OpticInterfaces = "eth0"
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.exec)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	cli := &mockEthtool{
		reports: map[string][]byte{
			"eth.1": fixture(t, "ddm.txt"),
			"eth_1": fixture(t, "ddm-no-fiber.txt"),
		},
	}
	c := newTestCollector(t, "eth.1 eth_1", cli)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	poll := newPoller(t, c)
	plan := poll()
	assert.Equal(t, map[string]map[string]float64{
		"eth.1": {"rx_power": -23570, "tx_power": 5580, "bias_current": 13088, "temperature": 38000, "voltage": 3484},
		"eth_1": {"rx_power": -40000, "tx_power": 4840, "bias_current": 12768, "temperature": 36750, "voltage": 3486},
	}, readings(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// A planner collision can merge two interfaces even when the store and chart coverage look correct.
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	want := make(map[string]map[string]bool)
	for iface := range cli.reports {
		want[iface] = make(map[string]bool)
		for ctx := range charts {
			want[iface][ctx] = true
		}
	}
	got := make(map[string]map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			iface := a.Labels["iface"]
			assert.Equal(t, map[string]string{"iface": iface}, a.Labels)
			if got[iface] == nil {
				got[iface] = make(map[string]bool)
			}
			got[iface][a.Meta.Context] = true
		}
	}
	assert.Equal(t, want, got)
}

func TestCollector_PowerDetection(t *testing.T) {
	tests := map[string]struct {
		report string
		field  string
		want   int64
	}{
		"transmitter only": {
			report: "Laser output power: 3.6119 mW / 5.58 dBm",
			field:  "tx_power",
			want:   5580,
		},
		"receiver only": {
			report: "Receiver signal average optical power: 0.0044 mW / -23.57 dBm",
			field:  "rx_power",
			want:   -23570,
		},
		"neither": {
			report: "Module temperature: 38.00 degrees C / 100.40 degrees F",
			field:  "temperature",
			want:   38000,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cli := &mockEthtool{
				reports: map[string][]byte{"eth0": []byte(test.report)},
			}
			c := newTestCollector(t, "eth0", cli)
			require.NoError(t, c.Check(t.Context()))

			// A later report cannot add fields the module did not expose at detection.
			cli.reports["eth0"] = fixture(t, "ddm.txt")
			poll := newPoller(t, c)
			plan := poll()
			assert.Equal(t, map[string]float64{test.field: float64(test.want)}, readings(c)["eth0"])
			var values []int64
			for _, action := range plan.Actions {
				if a, ok := action.(chartengine.UpdateChartAction); ok {
					for _, v := range a.Values {
						require.False(t, v.IsEmpty)
						values = append(values, v.Int64)
					}
				}
			}
			assert.Equal(t, []int64{test.want}, values)
		})
	}
}

func TestCollector_Gaps(t *testing.T) {
	cli := &mockEthtool{
		reports: map[string][]byte{
			"eth0": []byte("Module voltage: 3.5 V\nReceiver signal average optical power: 0.1 mW / -10.0 dBm"),
		},
	}
	c := newTestCollector(t, "eth0", cli)
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	cli.reports["eth0"] = []byte("Module voltage: 0 V")

	// Begin with a missing reading and stay there beyond both chart and store expiry defaults.
	var gapID string
	for i := range 13 {
		if i == 12 {
			// A non-finite power reading must also remain a gap.
			cli.reports["eth0"] = []byte("Module voltage: 0 V\nReceiver signal average optical power: 0 mW / -inf dBm")
		}
		plan := poll()
		var gaps []string
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction:
				t.Fatalf("removed chart %s while the module was configured", a.ChartID)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						gaps = append(gaps, a.ChartID)
					}
				}
			}
		}
		if i == 0 {
			require.Len(t, gaps, 1)
			gapID = gaps[0]
		}
		require.Equal(t, []string{gapID}, gaps)
		got := readings(c)["eth0"]
		assert.True(t, math.IsNaN(got["rx_power"]))
		assert.Contains(t, got, "voltage")
		assert.Zero(t, got["voltage"])
	}

	cli.reports["eth0"] = []byte("Module voltage: 3.4844 V\nReceiver signal average optical power: 0.01 mW / -19.9876 dBm")
	recovered := poll()
	assert.Equal(t, map[string]float64{"voltage": 3484, "rx_power": -19987}, readings(c)["eth0"])
	for _, action := range recovered.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && a.ChartID == gapID {
			require.Len(t, a.Values, 1)
			assert.False(t, a.Values[0].IsEmpty)
			assert.Equal(t, int64(-19987), a.Values[0].Int64)
			return
		}
	}
	t.Fatal("no update for the returning reading")
}

func TestCollector_FailedInterfaces(t *testing.T) {
	tests := map[string][]byte{
		"command failure":      nil,
		"no DDM":               fixture(t, "no-ddm.txt"),
		"unexpected output":    []byte("unexpected output"),
		"missing pair":         []byte("Laser output power: 1.0 mW"),
		"invalid second value": []byte("Module temperature: 20 degrees C / bad degrees F"),
		"invalid first value":  []byte("Laser output power: bad mW / 5.58 dBm"),
		"incomplete report":    []byte("Module voltage: 3 V\nLaser bias current: incomplete"),
	}
	for name, report := range tests {
		t.Run(name, func(t *testing.T) {
			cli := &mockEthtool{
				reports: map[string][]byte{"eth0": report},
			}
			c := newTestCollector(t, "eth0", cli)
			require.Error(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			c = newTestCollector(t, "eth0", cli)
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_PartialFailure(t *testing.T) {
	cli := &mockEthtool{
		reports: map[string][]byte{
			"eth1": []byte("Module voltage: 3 V"),
			"eth2": []byte("Module voltage: 4 V"),
		},
	}
	c := newTestCollector(t, "eth0 eth1 eth2", cli)
	require.NoError(t, c.Check(t.Context()))
	delete(cli.reports, "eth1")
	poll := newPoller(t, c)
	poll()
	cli.reports["eth0"] = []byte("Module voltage: 1 V")
	cli.reports["eth1"] = []byte("Module voltage: 2 V")
	cli.reports["eth2"] = []byte("Module voltage: 5 V")
	poll()
	assert.Equal(t, []string{"eth0", "eth1", "eth2", "eth1", "eth2", "eth2"}, cli.calls)
	got := readings(c)
	assert.NotContains(t, got, "eth0")
	assert.True(t, math.IsNaN(got["eth1"]["voltage"]))
	assert.Equal(t, map[string]float64{"voltage": 5000}, got["eth2"])

	delete(cli.reports, "eth2")
	before := c.MetricStore().Read().CollectMeta()
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	after := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
}

func TestCollector_RepeatedInterface(t *testing.T) {
	// Repeated names share one set of charts. Each reading uses its last value in this poll.
	cli := &sequenceCLI{
		reports: []string{
			"Module voltage: 3 V\nLaser bias current: 4 mA",
			"Module voltage: 5 V",
			"Module voltage: 6 V",
			"Module voltage: 7 V",
		},
	}
	c := newTestCollector(t, "eth0 eth0", cli)
	poll := newPoller(t, c)
	poll()
	assert.Equal(t, map[string]float64{"voltage": 5000, "bias_current": 4000}, readings(c)["eth0"])
	poll()
	assert.True(t, math.IsNaN(readings(c)["eth0"]["bias_current"]))
}

type sequenceCLI struct {
	reports []string
}

func (m *sequenceCLI) moduleEeprom(_ string) ([]byte, error) {
	report := m.reports[0]
	m.reports = m.reports[1:]
	return []byte(report), nil
}

func TestCollector_CanceledPoll(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli := &mockEthtool{
		reports: map[string][]byte{
			"eth0": []byte("Module voltage: 3 V"),
			"eth1": []byte("Module voltage: 4 V"),
		},
	}
	c := newTestCollector(t, "eth0 eth1", cli)
	require.NoError(t, c.Check(t.Context()))
	cli.cancelOn = "eth1"
	cli.cancel = cancel
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Empty(t, readings(c))

	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]map[string]float64{
		"eth0": {"voltage": 3000},
		"eth1": {"voltage": 4000},
	}, readings(c))
}

func newTestCollector(t *testing.T, interfaces string, cli ethtoolCli) *Collector {
	t.Helper()
	c := New()
	c.OpticInterfaces = interfaces
	require.NoError(t, c.Init(t.Context()))
	c.exec = cli
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

type mockEthtool struct {
	reports  map[string][]byte
	calls    []string
	cancelOn string
	cancel   context.CancelFunc
}

func (m *mockEthtool) moduleEeprom(iface string) ([]byte, error) {
	m.calls = append(m.calls, iface)
	if iface == m.cancelOn {
		m.cancel()
	}
	if data := m.reports[iface]; data != nil {
		return data, nil
	}
	return nil, errors.New("ethtool failed")
}

func readings(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(_ string, labels metrix.LabelView, value float64) {
		iface, _ := labels.Get("iface")
		field, _ := labels.Get(metrix.MeasureSetFieldLabel)
		if out[iface] == nil {
			out[iface] = make(map[string]float64)
		}
		out[iface][field] = value
	})
	return out
}

// Keep one planner across polls, using the same native template provider as the job.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	set, err := source.Capture()
	require.NoError(t, err)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	return func() chartengine.Plan {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		require.NoError(t, cycle.CommitCycleSuccess())
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{
			TemplateSet: set,
		})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}
