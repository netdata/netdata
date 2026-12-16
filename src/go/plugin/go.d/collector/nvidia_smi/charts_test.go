// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestChartTemplate(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func TestMetadataDocumentsChartLabels(t *testing.T) {
	var metadata struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Name    string
					Labels  []struct{ Name string }
					Metrics []struct{ Name string }
				}
			}
		}
	}
	raw, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &metadata))
	require.Len(t, metadata.Modules, 1)
	documented := map[string][]string{}
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		for _, metric := range scope.Metrics {
			for _, label := range scope.Labels {
				documented[metric.Name] = append(documented[metric.Name], label.Name)
			}
		}
	}
	for _, xml := range [][]byte{dataXMLA100SXM4MIG, dataXMLRTX4090Driver535} {
		c := New()
		c.exec = &mockNvidiaSmi{
			gpuInfo: xml,
		}
		plan := collectPlan(t, c, newEngine(t, c))
		require.NotEmpty(t, plan.Actions)
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok {
				assert.ElementsMatch(t, documented[a.Meta.Context], slices.Collect(maps.Keys(a.Labels)), a.Meta.Context)
			}
		}
	}
}

// A reading present only during detection still has a chart on the first poll.
// Compare against the same device with a reading, using one planner across the gap and recovery.
func TestCollector_ChartGaps(t *testing.T) {
	const gpu = "<gpu><uuid>GPU-A</uuid><product_name>A</product_name>"
	const end = "</gpu></nvidia_smi_log>"
	full := []byte(
		"<nvidia_smi_log>" + gpu + "<fan_speed>37 %</fan_speed><mig_mode><current_mig>Enabled</current_mig></mig_mode>" + end,
	)
	missing := []byte("<nvidia_smi_log>" + gpu + "<fan_speed>N/A</fan_speed>" + end)

	ref := New()
	ref.exec = &mockNvidiaSmi{
		gpuInfo: full,
	}
	baseline := collectPlan(t, ref, newEngine(t, ref))
	want := map[string][]chartengine.UpdateDimensionValue{}
	for _, action := range baseline.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			want[a.ChartID] = a.Values
		}
	}
	require.NotEmpty(t, want)
	c := New()
	mock := &mockNvidiaSmi{
		gpuInfo: full,
	}
	c.exec = mock
	require.NoError(t, c.Check(t.Context()))
	engine := newEngine(t, c)

	mock.gpuInfo = missing
	// Exceed both the chart expiry interval and the store's series retention.
	for i := range 12 {
		plan := collectPlan(t, c, engine)
		seen := map[string]bool{}
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.UpdateChartAction:
				seen[a.ChartID] = true
				require.Contains(t, want, a.ChartID)
				for _, v := range a.Values {
					if v.IsEmpty {
						continue
					}
					// Only the all-clear performance flags remain numeric.
					assert.Zero(t, v.Int64)
				}
			case chartengine.RemoveChartAction, chartengine.UpdateChartLabelsAction:
				t.Fatalf("unexpected change on poll %d: %v", i, a)
			}
		}
		assert.ElementsMatch(t, slices.Collect(maps.Keys(want)), slices.Collect(maps.Keys(seen)))
		got := c.MetricStore().Read(metrix.ReadFlatten())
		for _, name := range []string{"gpu_fan_speed_value", "gpu_mig_enabled", "gpu_mig_disabled", "gpu_mig_devices"} {
			var values []float64
			got.ForEachByName(name, func(_ metrix.LabelView, v float64) { values = append(values, v) })
			require.Len(t, values, 1, name)
			assert.True(t, math.IsNaN(values[0]), name)
		}
	}
	mock.gpuInfo = full
	recovered := map[string][]chartengine.UpdateDimensionValue{}
	for _, action := range collectPlan(t, c, engine).Actions {
		a, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok, "unexpected chart change: %v", action)
		recovered[a.ChartID] = a.Values
	}
	assert.Equal(t, want, recovered)
}

// Instance 1 exists on two GPUs. Reordering the GPUs keeps their original labels.
// A valid empty listing removes the final GPU, while a failed collection does not.
func TestCollector_DeviceLifecycle(t *testing.T) {
	const a = "<gpu><uuid>GPU-A</uuid><product_name>A</product_name>"
	const b = "<gpu><uuid>GPU-B</uuid><product_name>B</product_name>"
	const mig = "<mig_devices><mig_device><gpu_instance_id>1</gpu_instance_id></mig_device></mig_devices>"
	list := func(devices string) []byte { return []byte("<nvidia_smi_log>" + devices + "</nvidia_smi_log>") }
	c := New()
	mock := &mockNvidiaSmi{
		gpuInfo: list(a + mig + "</gpu>" + b + mig + "</gpu>"),
	}
	c.exec = mock
	require.NoError(t, c.Check(t.Context()))
	engine := newEngine(t, c)
	mock.gpuInfo = list(b + mig + "</gpu>" + a + mig + "</gpu>")
	gpuIDs, migIDs := map[string][]string{}, map[string][]string{}
	for _, action := range collectPlan(t, c, engine).Actions {
		create, ok := action.(chartengine.CreateChartAction)
		if !ok {
			continue
		}
		l := create.Labels
		if id := l["uuid"]; id != "" {
			assert.Equal(t, map[string]string{"GPU-A": "0", "GPU-B": "1"}[id], l["index"])
			assert.Equal(t, "GPU-"+l["product_name"], id)
			gpuIDs[id] = append(gpuIDs[id], create.ChartID)
		} else {
			id := l["gpu_uuid"]
			assert.Equal(t, "GPU-"+l["gpu_product_name"], id)
			assert.Equal(t, "1", l["gpu_instance_id"])
			migIDs[id] = append(migIDs[id], create.ChartID)
		}
	}
	require.NotEmpty(t, gpuIDs["GPU-A"])
	require.NotEmpty(t, migIDs["GPU-A"])
	require.Len(t, gpuIDs["GPU-B"], len(gpuIDs["GPU-A"]))
	require.Len(t, migIDs["GPU-B"], len(migIDs["GPU-A"]))

	mock.err = errors.New("query failed")
	require.Error(t, collectCycle(t.Context(), c))
	mock.err = nil
	checkRemoved := func(devices string, want []string) {
		t.Helper()
		mock.gpuInfo = list(devices)
		var removed []string
		for _, action := range collectPlan(t, c, engine).Actions {
			switch v := action.(type) {
			case chartengine.RemoveChartAction:
				removed = append(removed, v.ChartID)
			case chartengine.UpdateChartAction:
			default:
				t.Fatalf("unexpected chart change: %v", v)
			}
		}
		assert.ElementsMatch(t, want, removed)
	}
	checkRemoved(a+"</gpu>"+b+mig+"</gpu>", migIDs["GPU-A"])
	checkRemoved(b+mig+"</gpu>", gpuIDs["GPU-A"])
	checkRemoved("", slices.Concat(gpuIDs["GPU-B"], migIDs["GPU-B"]))

	mock.gpuInfo = list(b + "<fan_speed>42 %</fan_speed></gpu>")
	plan := collectPlan(t, c, engine)
	assert.Equal(t, 42.0, measuredValues(c)["gpu_fan_speed_value"])
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			assert.Equal(t, "0", create.Labels["index"])
		}
	}
}
