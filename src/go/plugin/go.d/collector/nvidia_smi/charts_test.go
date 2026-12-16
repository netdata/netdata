// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A GPU keeps the charts it had at detection, with gaps, for as long as it is listed without readings.
func TestCollector_UnavailableReadingsAreGaps(t *testing.T) {
	const optionalReadings = `<fan_speed>37 %</fan_speed>
		<voltage><graphics_volt>700 mV</graphics_volt></voltage>
		<mig_mode><current_mig>Enabled</current_mig></mig_mode>`
	withReadings := gpuListing("<gpu><uuid>GPU-A</uuid>" + optionalReadings + "</gpu>")
	withoutReadings := gpuListing("<gpu><uuid>GPU-A</uuid></gpu>")

	reference := newTestCollector(&fakeSMI{
		data: withReadings,
	})
	want := createdContexts(collectPlan(t, reference, newTestEngine(t, reference)))
	require.Contains(t, want, "nvidia_smi.gpu_fan_speed_perc")

	// The readings are available during detection only, so even the first collection has none.
	smi := &fakeSMI{
		data: withReadings,
	}
	c := newTestCollector(smi)
	require.NoError(t, c.Check(t.Context()))
	engine := newTestEngine(t, c)
	smi.data = withoutReadings
	plan := collectPlan(t, c, engine)
	assert.ElementsMatch(t, want, createdContexts(plan))
	assertOnlyPerformanceStateHasValues(t, plan)

	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan = collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assertOnlyPerformanceStateHasValues(t, plan)
	}

	smi.data = withReadings
	plan = collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	assert.Equal(t, []string{
		"nvidia_smi_gpu_fan_speed_perc_GPU-A",
		"nvidia_smi_gpu_mig_devices_count_GPU-A",
		"nvidia_smi_gpu_mig_mode_current_status_GPU-A",
		"nvidia_smi_gpu_performance_state_GPU-A",
		"nvidia_smi_gpu_voltage_GPU-A",
	}, chartsWithValues(plan))
}

func TestCollector_UnsupportedReadingsHaveNoCharts(t *testing.T) {
	contexts := func(t *testing.T, body string) []string {
		c := newTestCollector(&fakeSMI{
			data: gpuListing("<gpu><uuid>GPU-A</uuid>" + body + "</gpu>"),
		})
		return createdContexts(collectPlan(t, c, newTestEngine(t, c)))
	}
	unsupported := contexts(t, "")

	for name, tc := range map[string]struct {
		body string
		want []string // contexts that a GPU with only a UUID does not have
	}{
		"N/A": {
			body: `<fan_speed>N/A</fan_speed><voltage><graphics_volt>[N/A]</graphics_volt></voltage>
			<mig_mode><current_mig>N/A</current_mig></mig_mode>`,
		},
		"fan speed": {
			body: "<fan_speed>30 %</fan_speed>",
			want: []string{"nvidia_smi.gpu_fan_speed_perc"},
		},
		"GPU utilization": {
			body: "<utilization><gpu_util>1 %</gpu_util></utilization>",
			want: []string{"nvidia_smi.gpu_utilization"},
		},
		"memory utilization": {
			body: "<utilization><memory_util>1 %</memory_util></utilization>",
			want: []string{"nvidia_smi.gpu_memory_utilization"},
		},
		"decoder utilization": {
			body: "<utilization><decoder_util>1 %</decoder_util></utilization>",
			want: []string{"nvidia_smi.gpu_decoder_utilization"},
		},
		"encoder utilization": {
			body: "<utilization><encoder_util>1 %</encoder_util></utilization>",
			want: []string{"nvidia_smi.gpu_encoder_utilization"},
		},
		"voltage": {
			body: "<voltage><graphics_volt>700 mV</graphics_volt></voltage>",
			want: []string{"nvidia_smi.gpu_voltage"},
		},
		"power draw": {
			body: "<power_readings><power_draw>20 W</power_draw></power_readings>",
			want: []string{"nvidia_smi.gpu_power_draw"},
		},
		"MIG mode": {
			body: "<mig_mode><current_mig>Disabled</current_mig></mig_mode>",
			want: []string{"nvidia_smi.gpu_mig_mode_current_status", "nvidia_smi.gpu_mig_devices_count"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.ElementsMatch(t, slices.Concat(unsupported, tc.want), contexts(t, tc.body))
		})
	}
}

// The charts of a GPU and of a MIG GPU instance live exactly as long as nvidia-smi lists them.
func TestCollector_DeviceLifecycle(t *testing.T) {
	const (
		migDevices = "<mig_devices><mig_device><gpu_instance_id>1</gpu_instance_id></mig_device></mig_devices>"

		gpuA    = "<gpu><uuid>GPU-A</uuid></gpu>"
		gpuAMIG = "<gpu><uuid>GPU-A</uuid>" + migDevices + "</gpu>"
		gpuB    = "<gpu><uuid>GPU-B</uuid></gpu>"
		gpuBMIG = "<gpu><uuid>GPU-B</uuid>" + migDevices + "</gpu>"
	)
	smi := &fakeSMI{
		data: gpuListing(gpuAMIG, gpuBMIG),
	}
	c := newTestCollector(smi)
	require.NoError(t, c.Check(t.Context()))
	engine := newTestEngine(t, c)
	charts := make(liveCharts)

	all := []string{"GPU-A index 0", "GPU-A instance 1", "GPU-B index 1", "GPU-B instance 1"}
	for _, step := range []struct {
		name    string
		listing []byte // nil makes the query fail
		want    []string
	}{
		{
			name:    "GPUs with the same instance ID",
			listing: gpuListing(gpuAMIG, gpuBMIG),
			want:    all,
		},
		{
			name: "failed query",
			want: all,
		},
		{
			name:    "GPUs keep their index when the order changes, even after a failure",
			listing: gpuListing(gpuBMIG, gpuAMIG),
			want:    all,
		},
		{
			name:    "instance removed",
			listing: gpuListing(gpuA, gpuBMIG),
			want:    []string{"GPU-A index 0", "GPU-B index 1", "GPU-B instance 1"},
		},
		{
			name:    "GPU removed",
			listing: gpuListing(gpuBMIG),
			want:    []string{"GPU-B index 1", "GPU-B instance 1"},
		},
		{
			name:    "last GPU removed",
			listing: gpuListing(),
			want:    nil,
		},
		{
			name:    "GPU returns with its current index",
			listing: gpuListing(gpuB),
			want:    []string{"GPU-B index 0"},
		},
	} {
		if step.listing == nil {
			smi.queryErr = errors.New("query failed")
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err, step.name)
			smi.queryErr = nil
		} else {
			smi.data = step.listing
			charts.apply(collectPlan(t, c, engine))
		}
		require.Equal(t, step.want, charts.devices(), step.name)
	}
}

// liveCharts maps the ID of each existing chart to the device it belongs to.
type liveCharts map[string]string

func (l liveCharts) apply(plan chartengine.Plan) {
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			l[action.ChartID] = deviceOf(action.Labels)
		case chartengine.UpdateChartLabelsAction:
			l[action.ChartID] = deviceOf(action.Labels)
		case chartengine.RemoveChartAction:
			delete(l, action.ChartID)
		}
	}
}

func (l liveCharts) devices() []string {
	return slices.Compact(slices.Sorted(maps.Values(l)))
}

func deviceOf(labels map[string]string) string {
	if id, ok := labels["gpu_instance_id"]; ok {
		return labels["gpu_uuid"] + " instance " + id
	}
	return labels["uuid"] + " index " + labels["index"]
}

func newTestEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func createdContexts(plan chartengine.Plan) []string {
	var contexts []string
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			contexts = append(contexts, create.Meta.Context)
		}
	}
	return contexts
}

// chartsWithValues returns the IDs of the updated charts that have at least one value.
func chartsWithValues(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		if slices.ContainsFunc(update.Values, func(v chartengine.UpdateDimensionValue) bool { return !v.IsEmpty }) {
			ids = append(ids, update.ChartID)
		}
	}
	slices.Sort(ids)
	return ids
}

// The performance state chart shows every state as inactive when the GPU reports none.
func assertOnlyPerformanceStateHasValues(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	assert.Equal(t, []string{"nvidia_smi_gpu_performance_state_GPU-A"}, chartsWithValues(plan))
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		if _, ok := action.(chartengine.UpdateChartAction); !ok {
			assert.Failf(t, "unexpected chart change", "%T %v", action, action)
		}
	}
}
