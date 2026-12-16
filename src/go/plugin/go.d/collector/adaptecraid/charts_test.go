// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"maps"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const temperatureContext = "adaptecraid.physical_device_temperature"

// Detection fixes the labels and the charts of a device, even when its first collection reports something else.
func TestCollector_DetectionFixesChartsAndLabels(t *testing.T) {
	arcconf := &fakeArcconf{
		logical:  []byte(logicalDeviceReport(0, "Optimal")),
		physical: []byte(physicalDeviceReport(0, "Online") + "S.M.A.R.T. warnings : 7\nTemperature : 42 C/ 107 F\n"),
	}
	reference := newTestCollector(arcconf)
	want := createdCharts(collectPlan(t, reference, newTestEngine(t, reference)))
	require.Contains(t, want, temperatureContext)

	c := newTestCollector(arcconf)
	require.NoError(t, c.Check(t.Context()))
	arcconf.logical = []byte(
		"Logical Device number 0\nLogical Device name : renamed\nStatus of Logical Device : Optimal\n",
	)
	arcconf.physical = []byte(
		"Device #0\nState : Online\nModel : replaced\nS.M.A.R.T. warnings : unknown\nTemperature :\n",
	)
	plan := collectPlan(t, c, newTestEngine(t, c))

	assert.Equal(t, want, createdCharts(plan))
	assert.Equal(t, []string{
		"adaptecraid_logical_device_status_0",
		"adaptecraid_physical_device_state_0",
	}, chartsWithValues(plan), "the readings that the report no longer has are gaps")
}

func TestCollector_TemperatureChartNeedsReadingAtFirstSight(t *testing.T) {
	for name, reading := range map[string]string{
		"no field":      "",
		"blank":         "Temperature :\n",
		"not supported": "Temperature : Not Supported\n",
	} {
		t.Run(name, func(t *testing.T) {
			arcconf := &fakeArcconf{
				logical:  []byte(logicalDeviceReport(0, "Optimal")),
				physical: []byte(physicalDeviceReport(0, "Online") + reading),
			}
			c := newTestCollector(arcconf)
			engine := newTestEngine(t, c)
			assert.NotContains(t, createdCharts(collectPlan(t, c, engine)), temperatureContext)

			arcconf.physical = []byte(physicalDeviceReport(0, "Online") + "Temperature : 42 C/ 107 F\n")
			assert.Empty(t, createdCharts(collectPlan(t, c, engine)))
		})
	}
}

// A device that the reports stop listing keeps its charts, with gaps in both health dimensions, so it is shown neither
// as healthy nor as failed.
func TestCollector_MissingDevicesLeaveGaps(t *testing.T) {
	const readings = "S.M.A.R.T. warnings : 0\nTemperature : 42 C/ 107 F\n"
	logical0, logical1 := logicalDeviceReport(0, "Optimal"), logicalDeviceReport(1, "Optimal")
	physical0, physical1 := physicalDeviceReport(0, "Online")+readings, physicalDeviceReport(1, "Online")+readings
	arcconf := &fakeArcconf{
		logical:  []byte(logical0 + logical1),
		physical: []byte(physical0 + physical1),
	}
	c := newTestCollector(arcconf)
	engine := newTestEngine(t, c)
	all := chartsWithValues(collectPlan(t, c, engine))

	arcconf.logical, arcconf.physical = []byte(logical1), []byte(physical1)
	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan := collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, []string{
			"adaptecraid_logical_device_status_1",
			"adaptecraid_physical_device_smart_warnings_1",
			"adaptecraid_physical_device_state_1",
			"adaptecraid_physical_device_temperature_1",
		}, chartsWithValues(plan))
	}

	arcconf.logical, arcconf.physical = []byte(logical0+logical1), []byte(physical0+physical1)
	plan := collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	assert.Equal(t, all, chartsWithValues(plan))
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
	require.NoError(t, collectCycle(t.Context(), c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

// createdCharts returns the labels of the created charts by context.
func createdCharts(plan chartengine.Plan) map[string][]map[string]string {
	charts := make(map[string][]map[string]string)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			charts[create.Meta.Context] = append(charts[create.Meta.Context], maps.Clone(create.Labels))
		}
	}
	return charts
}

// chartsWithValues returns the sorted IDs of the charts that have a value in at least one dimension.
func chartsWithValues(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if ok &&
			slices.ContainsFunc(update.Values, func(v chartengine.UpdateDimensionValue) bool { return !v.IsEmpty }) {
			ids = append(ids, update.ChartID)
		}
	}
	slices.Sort(ids)
	return ids
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		switch action.(type) {
		case chartengine.UpdateChartAction:
		default:
			t.Errorf("unexpected chart change: %T %+v", action, action)
		}
	}
}
