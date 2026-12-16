// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	// Windows resolves arcconf directly. Other platforms run it through ndsudo.
	collecttest.InstallFakeExecutable(t, "arcconf")
	c := New()
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.exec)
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())

	c := New()
	c.exec = fixtureExec(t, "current", "current")
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())

	c = New()
	c.exec = fixtureExec(t, "current", "current")
	require.NoError(t, collectCycle(t.Context(), c))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	for name, test := range map[string]struct {
		ld, pd string
		disks  int
	}{
		"old":                {"old", "old", 4},
		"current":            {"current", "current", 6},
		"enclosure excluded": {"current", "with-enclosure", 12},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = fixtureExec(t, test.ld, test.pd)
			require.NoError(t, c.Check(t.Context()))
			assert.Empty(t, readings(t, c))
			require.NoError(t, collectCycle(t.Context(), c))

			want := map[string]float64{
				"logical_device_ok/0":       1,
				"logical_device_critical/0": 0,
			}
			for i := range test.disks {
				number := strconv.Itoa(i)
				want["physical_device_ok/"+number] = 1
				want["physical_device_critical/"+number] = 0
				want["physical_device_smart_warnings/"+number] = 0
			}
			assert.Equal(t, want, readings(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_HealthAndReadings(t *testing.T) {
	c := New()
	c.exec = &mockArcconfExec{
		ldData: []byte("Logical Device number 2\nStatus of Logical Device : Degraded"),
		pdData: []byte(`Device #2
Device is a Hard drive
State : Failed
S.M.A.R.T. warnings : 7
Temperature : 42 C/ 107 F
Device #5
Device is a Hard drive
State : Raw (Pass Through)
S.M.A.R.T. warnings : 0
Temperature : Not Supported`),
	}
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, map[string]float64{
		"logical_device_ok/2":                   0,
		"logical_device_critical/2":             1,
		"physical_device_ok/2":                  0,
		"physical_device_critical/2":            1,
		"physical_device_smart_warnings/2":      7,
		"physical_device_temperature_celsius/2": 42,
		"physical_device_ok/5":                  1,
		"physical_device_critical/5":            0,
		"physical_device_smart_warnings/5":      0,
	}, readings(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	good := fixtureExec(t, "current", "current")
	failure := errors.New("command failed")
	for name, test := range map[string]struct {
		exec mockArcconfExec
		want string
	}{
		"logical command": {mockArcconfExec{
			ldErr: failure,
		}, "logical devices"},
		"physical command": {mockArcconfExec{
			ldData: good.ldData,
			pdErr:  failure,
		}, "physical devices"},
		"empty logical": {mockArcconfExec{}, "no logical devices"},
		"unexpected logical": {mockArcconfExec{
			ldData: []byte("invalid"),
		}, "no logical devices"},
		"empty physical": {mockArcconfExec{
			ldData: good.ldData,
		}, "no physical devices"},
		"unexpected physical": {mockArcconfExec{
			ldData: good.ldData,
			pdData: []byte("invalid"),
		}, "no physical devices"},
		"only enclosure": {
			mockArcconfExec{
				ldData: good.ldData,
				pdData: []byte("Device #0\nDevice is an Enclosure Services Device"),
			},
			"no physical devices",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &test.exec
			require.ErrorContains(t, c.Check(t.Context()), test.want)
			require.ErrorContains(t, collectCycle(t.Context(), c), test.want)
			assert.Empty(t, readings(t, c))
		})
	}
}

func TestCollector_AbortAndRetry(t *testing.T) {
	c := New()
	exec := fixtureExec(t, "current", "current")
	c.exec = exec
	require.NoError(t, collectCycle(t.Context(), c))
	before := readings(t, c)
	seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	exec.ldData = []byte("Logical Device number 0\nStatus of Logical Device : Failed")
	exec.pdErr = errors.New("failed to read disks")
	require.ErrorIs(t, collectCycle(t.Context(), c), exec.pdErr)
	assert.Equal(t, before, readings(t, c))
	assert.Equal(t, seq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	exec.pdErr = nil
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, before, readings(t, c))
	assert.Equal(t, seq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	require.NoError(t, collectCycle(t.Context(), c))
	before["logical_device_ok/0"] = 0
	before["logical_device_critical/0"] = 1
	assert.Equal(t, before, readings(t, c))
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func readings(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	got := make(map[string]float64)
	// ReadRaw also exposes the last committed snapshot after an aborted cycle.
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		number, ok := labels.Get("ld_number")
		if !ok {
			number, ok = labels.Get("pd_number")
		}
		require.True(t, ok)
		key := name + "/" + number
		require.NotContains(t, got, key)
		got[key] = value
	})
	return got
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func fixtureExec(t *testing.T, ld, pd string) *mockArcconfExec {
	t.Helper()
	return &mockArcconfExec{
		ldData: readFile(t, "testdata/getconfig-ld-"+ld+".txt"),
		pdData: readFile(t, "testdata/getconfig-pd-"+pd+".txt"),
	}
}

type mockArcconfExec struct {
	ldData, pdData []byte
	ldErr, pdErr   error
}

func (m *mockArcconfExec) logicalDevicesInfo() ([]byte, error) {
	return m.ldData, m.ldErr
}

func (m *mockArcconfExec) physicalDevicesInfo() ([]byte, error) {
	return m.pdData, m.pdErr
}
