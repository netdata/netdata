// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["w1sensor"], New().Config)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.SensorsPath = ""
	assert.ErrorContains(t, c.Init(t.Context()), "no sensors path")
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, "testdata/devices")
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	plan := newPoller(t, c)()
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// The dimension name depends on the sensor, so the static metadata check skips it.
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NotEmpty(t, module.Metrics)
	require.NotEmpty(t, module.Metrics[0].Dimensions)
	pattern := strings.Trim(module.Metrics[0].Dimensions[0], "`")

	charts := make(map[string]string)
	temps := chartTemperatures(t, plan, charts)
	for _, action := range plan.Actions {
		if dim, ok := action.(chartengine.CreateDimensionAction); ok {
			assert.Equal(t, strings.ReplaceAll(pattern, "{sensor_id}", charts[dim.ChartID]), dim.Name)
		}
	}
	assert.Equal(t, map[string]int64{
		"28-01204e9d2fa0": 124,
		"28-01204e9d2fa1": 299,
		"28-01204e9d2fa2": 107,
		"28-01204e9d2fa3": 229,
	}, temps)
}

// The kernel lists the devices of a bus as symlinks.
func TestCollector_SymlinkedSensors(t *testing.T) {
	devices, bus := t.TempDir(), t.TempDir()
	writeSensor(t, devices, "28-01204e9d2fa0", "12435")
	require.NoError(t, os.Symlink(filepath.Join(devices, "28-01204e9d2fa0"), filepath.Join(bus, "28-01204e9d2fa0")))
	require.NoError(t, os.Symlink(filepath.Join(devices, "removed"), filepath.Join(bus, "28-01204e9d2fa1")))
	require.NoError(t, os.WriteFile(filepath.Join(bus, "28-file"), nil, 0600))

	c := newTestCollector(t, bus)
	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, map[string]int64{"28-01204e9d2fa0": 124}, chartTemperatures(t, newPoller(t, c)(), map[string]string{}))
}

func TestCollector_NoSensors(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "01-ignored", "bad")
	require.NoError(t, os.Mkdir(filepath.Join(root, "3b-missing"), 0700))

	for name, test := range map[string]struct {
		path    string
		wantErr string
	}{
		"missing directory": {path: filepath.Join(root, "missing"), wantErr: "no such file or directory"},
		"no readings":       {path: root, wantErr: "no w1 sensors found"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.path)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
		})
	}
}

func TestCollector_Abort(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "10-first", "12435")
	writeSensor(t, root, "22-second", "29960")
	c := newTestCollector(t, root)
	readings := func() map[string]float64 {
		values := make(map[string]float64)
		c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()).ForEachSeries(
			func(_ string, labels metrix.LabelView, value float64) {
				id, _ := labels.Get("sensor_id")
				values[id] = value
			})
		return values
	}

	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)
	charts := make(map[string]string)
	chartTemperatures(t, poll(), charts)

	writeSensor(t, root, "10-first", "0")
	writeSensor(t, root, "22-second", "bad")
	// This sensor is discovered before the malformed file, and is gone by recovery.
	writeSensor(t, root, "10-transient", "12345")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, strconv.ErrSyntax)
	meta := c.MetricStore().Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
	assert.EqualValues(t, 1, meta.LastSuccessSeq)
	assert.Equal(t, map[string]float64{"10-first": 124, "22-second": 299}, readings())

	require.NoError(t, os.Remove(filepath.Join(root, "10-transient", "w1_slave")))
	writeSensor(t, root, "22-second", "29960")
	assert.Equal(t, map[string]int64{"10-first": 0, "22-second": 299}, chartTemperatures(t, poll(), charts))
	assert.ElementsMatch(t, []string{"10-first", "10-transient", "22-second"}, slices.Collect(maps.Values(charts)))
}

func TestCollector_SensorLifecycle(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "28-lab.1", "12345")
	writeSensor(t, root, "28-lab_1", "22500")
	c := newTestCollector(t, root)
	require.NoError(t, c.Check(t.Context()))
	collect := newPoller(t, c)

	// A failed first poll must not forget a sensor that was present at detection.
	require.NoError(t, os.Remove(filepath.Join(root, "28-lab.1", "w1_slave")))
	require.NoError(t, os.Remove(filepath.Join(root, "28-lab_1", "w1_slave")))
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "no w1 sensors found")

	writeSensor(t, root, "28-lab.1", "0")
	charts := make(map[string]string)
	poll := func() map[string]int64 {
		t.Helper()
		return chartTemperatures(t, collect(), charts)
	}

	// Stay absent beyond both chart expiry and metric retention defaults.
	for range 12 {
		assert.Equal(t, map[string]int64{"28-lab.1": 0}, poll())
		assert.ElementsMatch(t, []string{"28-lab.1", "28-lab_1"}, slices.Collect(maps.Values(charts)))
	}
	writeSensor(t, root, "28-lab_1", "-1856")
	writeSensor(t, root, "42-new", "26000")
	writeSensor(t, root, "3b-new", "30000")
	assert.Equal(t, map[string]int64{"28-lab.1": 0, "28-lab_1": -18, "42-new": 260, "3b-new": 300}, poll())
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, "testdata/devices")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// Keep the same planner across polls, including changes to the native template set.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	_, err = source.Capture()
	require.NoError(t, err)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	return func() chartengine.Plan {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		set, err := source.Capture()
		require.NoError(t, err)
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

func chartTemperatures(t *testing.T, plan chartengine.Plan, charts map[string]string) map[string]int64 {
	t.Helper()
	values := make(map[string]int64)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			id := a.Labels["sensor_id"]
			require.NotEmpty(t, id)
			assert.Equal(t, map[string]string{"sensor_id": id}, a.Labels)
			require.NotContains(t, charts, a.ChartID)
			charts[a.ChartID] = id
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
			t.Fatalf("unexpected sensor removal: %+v", a)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					values[charts[a.ChartID]] = v.Int64
				}
			}
		}
	}
	return values
}

func newTestCollector(t *testing.T, path string) *Collector {
	t.Helper()
	c := New()
	c.SensorsPath = path
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func writeSensor(t *testing.T, root, id, temperature string) {
	t.Helper()
	dir := filepath.Join(root, id)
	require.NoError(t, os.MkdirAll(dir, 0700))
	data := "crc YES\nvalue t=" + temperature + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "w1_slave"), []byte(data), 0600))
}
