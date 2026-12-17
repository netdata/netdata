// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"maps"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The ID of a chart ends with the disk ID, so a disk name can complete the chart ID of another disk.
func TestCollector_ChartIDsDoNotCollide(t *testing.T) {
	c := newTestCollector(&fakeDaemon{
		response: "|/dev/sda|A|30|C||/dev/sensor_status_sda|B|40|C|",
	})

	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	want := make(map[string][]map[string]string)
	for context := range charts {
		want[context] = []map[string]string{
			{"disk_id": "sda", "model": "A"},
			{"disk_id": "sensor_status_sda", "model": "B"},
		}
	}

	got := make(map[string][]map[string]string) // labels by context
	for _, chart := range createdCharts(collectPlan(t, c, newTestEngine(t, c))) {
		got[chart.Meta.Context] = append(got[chart.Meta.Context], chart.Labels)
	}
	require.Len(t, got, len(want))
	for context := range want {
		assert.ElementsMatch(t, want[context], got[context], context)
	}
}

// Detection decides which charts exist, even when the first collection reports less.
func TestCollector_DetectedDisksHaveChartsFromFirstCollection(t *testing.T) {
	daemon := &fakeDaemon{
		response: "|/dev/asleep|A|30|C||/dev/gone|B|20|C|",
	}
	c := newTestCollector(daemon)
	require.NoError(t, c.Check(t.Context()))

	daemon.response = "|/dev/asleep|replaced|SLP|*|"
	plan := collectPlan(t, c, newTestEngine(t, c))

	assert.Equal(t, map[string]string{
		"hddtemp_disk_sensor_status_asleep": "A",
		"hddtemp_disk_sensor_status_gone":   "B",
		"hddtemp_disk_temperature_asleep":   "A",
		"hddtemp_disk_temperature_gone":     "B",
	}, createdChartModels(plan))
	assert.Equal(t, map[string]map[string]int64{
		"hddtemp_disk_sensor_status_asleep": sensorStatusValues("slp"),
		"hddtemp_disk_sensor_status_gone":   {},
		"hddtemp_disk_temperature_asleep":   {},
		"hddtemp_disk_temperature_gone":     {},
	}, chartValues(plan))
}

// The daemon reports "???" as the model of a disk that it cannot open.
func TestCollector_TemperatureChartAppearsWithFirstTemperature(t *testing.T) {
	daemon := &fakeDaemon{
		response: "|/dev/sda|???|ERR|*|",
	}
	c := newTestCollector(daemon)
	engine := newTestEngine(t, c)
	assert.Equal(t, map[string]string{
		"hddtemp_disk_sensor_status_sda": "???",
	}, createdChartModels(collectPlan(t, c, engine)))

	daemon.response = "|/dev/sda|A|0|C|"
	plan := collectPlan(t, c, engine)
	assert.Equal(t, map[string]string{
		"hddtemp_disk_temperature_sda": "A",
	}, createdChartModels(plan))
	assert.Equal(t, map[string]map[string]int64{
		"hddtemp_disk_sensor_status_sda": sensorStatusValues("ok"),
		"hddtemp_disk_temperature_sda":   {"temperature": 0},
	}, chartValues(plan))
}

// A missing disk has gaps in every sensor status, so it is shown neither as working nor as failed.
func TestCollector_MissingReadingsLeaveGaps(t *testing.T) {
	daemon := &fakeDaemon{
		response: "|/dev/sda|A|30|C||/dev/sdb|B|40|C|",
	}
	c := newTestCollector(daemon)
	engine := newTestEngine(t, c)
	want := chartValues(collectPlan(t, c, engine))

	daemon.response = "|/dev/sda|A|SLP|*|"
	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan := collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, map[string]map[string]int64{
			"hddtemp_disk_sensor_status_sda": sensorStatusValues("slp"),
			"hddtemp_disk_sensor_status_sdb": {},
			"hddtemp_disk_temperature_sda":   {},
			"hddtemp_disk_temperature_sdb":   {},
		}, chartValues(plan))
	}

	// A replaced disk continues the charts of the old one, with the old model.
	daemon.response = "|/dev/sda|A|30|C||/dev/sdb|replaced|40|C|"
	plan := collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	assert.Equal(t, want, chartValues(plan))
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

// createdCharts returns the created charts by chart ID.
func createdCharts(plan chartengine.Plan) map[string]chartengine.CreateChartAction {
	charts := make(map[string]chartengine.CreateChartAction)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			create.Labels = maps.Clone(create.Labels)
			charts[create.ChartID] = create
		}
	}
	return charts
}

// createdChartModels returns the model label of the created charts by chart ID.
func createdChartModels(plan chartengine.Plan) map[string]string {
	models := make(map[string]string)
	for id, chart := range createdCharts(plan) {
		models[id] = chart.Labels["model"]
	}
	return models
}

// chartValues returns the dimension values of the updated charts by chart ID, without gaps.
func chartValues(plan chartengine.Plan) map[string]map[string]int64 {
	charts := make(map[string]map[string]int64)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		charts[update.ChartID] = make(map[string]int64)
		for _, v := range update.Values {
			if !v.IsEmpty {
				charts[update.ChartID][v.Name] = v.Int64
			}
		}
	}
	return charts
}

func sensorStatusValues(active string) map[string]int64 {
	values := make(map[string]int64)
	for _, status := range sensorStatuses {
		values[status] = 0
	}
	values[active] = 1
	return values
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, action)
	}
}
