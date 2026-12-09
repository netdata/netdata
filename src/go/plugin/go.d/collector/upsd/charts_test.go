// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChartArtifacts(t *testing.T) {
	c := New()
	tpl := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, tpl)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/upsd.conf")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, tpl, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, tpl)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	// The alert result uses "%" for percentages and "seconds ago" for the age of the load chart.
	// Compare their lookup dimensions and expressions in the unit of the source chart.
	for i, alert := range alerts {
		switch {
		case alert.Units == "%", alert.Name == "upsd_ups_last_collected_secs" && alert.Units == "seconds ago":
			alerts[i].Units = "percentage"
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics, collecttest.HealthAlertsCheck{ChartTemplate: tpl}))
}

func newChartEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectCycle(t *testing.T, c *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(t.Context()); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t, c))
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	attempt, err := engine.PreparePlan(reader)
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func parityUnit() upsUnit {
	return upsUnit{name: "lab.ups", vars: map[string]string{
		"device.model":             "Model A",
		"device.mfr":               "Example",
		"device.serial":            "unit-1",
		"device.type":              "ups",
		"battery.type":             "PbAc",
		"ups.load":                 "12.34",
		"ups.realpower.nominal":    "950",
		"ups.realpower":            "125.75",
		"ups.temperature":          "27.50",
		"ups.status":               " OL  CHRG  ALARM ",
		"battery.charge":           "89.75",
		"battery.runtime":          "301",
		"battery.voltage":          "25.41",
		"battery.voltage.nominal":  "24",
		"input.voltage":            "230.56",
		"input.voltage.nominal":    "230",
		"input.current":            "3.75",
		"input.current.nominal":    "5",
		"input.frequency":          "49.97",
		"input.frequency.nominal":  "50",
		"output.voltage":           "228.12",
		"output.voltage.nominal":   "220",
		"output.current":           "2.25",
		"output.current.nominal":   "4",
		"output.frequency":         "59.95",
		"output.frequency.nominal": "60",
	}}
}

// The fixture was captured from the V1 collector's Charts and Collect for parityUnit.
func TestCollector_V1ChartParity(t *testing.T) {
	unit := parityUnit()
	c := collectorWithConn(t, &mockUpsdConn{units: []upsUnit{unit}})
	plan := collectPlan(t, c, newChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	wantLabels := map[string]string{
		"ups_name": "lab.ups", "battery_type": "PbAc", "device_model": "Model A", "device_serial": "unit-1",
		"device_manufacturer": "Example", "device_type": "ups",
	}
	charts := make(map[string]chartengine.CreateChartAction)
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	rows := map[string][]string{}
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Equal(t, wantLabels, a.Labels)
			charts[a.ChartID] = a
		case chartengine.CreateDimensionAction:
			dims[[2]string{a.ChartID, a.Name}] = a
		case chartengine.UpdateChartAction:
			chart := charts[a.ChartID].Meta
			for _, v := range a.Values {
				require.False(t, v.IsEmpty, "%s/%s", chart.Context, v.Name)
				d := dims[[2]string{a.ChartID, v.Name}]
				rows[chart.Context] = append(rows[chart.Context], fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					chart.Context, chart.Family, chart.Title, chart.Type, chart.Units, chart.Priority, v.Name, d.Algorithm,
					d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64))
			}
		}
	}
	golden, err := os.ReadFile("testdata/v1-charts.tsv")
	require.NoError(t, err)
	_, records, _ := strings.Cut(strings.TrimSpace(string(golden)), "\n")
	want := map[string][]string{}
	for line := range strings.SplitSeq(records, "\n") {
		ctx, _, _ := strings.Cut(line, "\t")
		want[ctx] = append(want[ctx], line)
	}
	assert.Equal(t, want, rows)
}

// Observe the same committed planner across late readings, long gaps, failed polls and inventory changes.
func TestCollector_ChartLifecycle(t *testing.T) {
	unit := upsUnit{name: "a", vars: map[string]string{varUpsStatus: "OL"}}
	other := upsUnit{name: "ab", vars: map[string]string{varUpsLoad: "0", varBatteryCharge: "90"}}
	mock := &mockUpsdConn{units: []upsUnit{unit, other}}
	c := collectorWithConn(t, mock)
	engine := newChartEngine(t, c)
	created := func(plan chartengine.Plan, unit, ctx string) string {
		t.Helper()
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["ups_name"] == unit && a.Meta.Context == ctx {
				return a.ChartID
			}
		}
		return ""
	}
	checkValue := func(plan chartengine.Plan, id string, want chartengine.UpdateDimensionValue) {
		t.Helper()
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.UpdateChartAction); ok && a.ChartID == id {
				require.Equal(t, []chartengine.UpdateDimensionValue{want}, a.Values)
				return
			}
		}
		t.Fatalf("no update for %s", id)
	}
	first := collectPlan(t, c, engine)
	require.Empty(t, created(first, "a", "upsd.ups_load"))
	otherLoad := created(first, "ab", "upsd.ups_load")
	require.NotEmpty(t, otherLoad)
	unit.vars[varUpsLoad] = "22.5"
	unit.vars[varUpsRealPowerNominal] = "400"
	late := collectPlan(t, c, engine)
	load := created(late, "a", "upsd.ups_load")
	watts := created(late, "a", "upsd.ups_load_usage")
	require.NotEmpty(t, load)
	require.NotEmpty(t, watts)
	checkValue(late, load, chartengine.UpdateDimensionValue{Name: "load", Int64: 2250, Float64: 2250})
	checkValue(late, watts, chartengine.UpdateDimensionValue{Name: "load_usage", Int64: 9000, Float64: 9000})
	delete(unit.vars, varUpsLoad)
	for range 12 {
		p := collectPlan(t, c, engine)
		checkValue(p, load, chartengine.UpdateDimensionValue{Name: "load", IsEmpty: true})
		checkValue(p, watts, chartengine.UpdateDimensionValue{Name: "load_usage", IsEmpty: true})
	}
	// A partial or wholly unreadable poll must leave the published inventory and clocks alone.
	clear(unit.vars)
	mock.units = []upsUnit{unit}
	mock.errOnUpsUnits = true
	require.Error(t, collectCycle(t, c))
	mock.errOnUpsUnits = false
	require.Error(t, collectCycle(t, c))
	unit.vars[varUpsLoad] = "0"
	recovery := collectPlan(t, c, engine)
	checkValue(recovery, load, chartengine.UpdateDimensionValue{Name: "load"})
	removed := func(p chartengine.Plan) []string {
		var ids []string
		for _, action := range p.Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				ids = append(ids, a.ChartID)
			}
		}
		return ids
	}
	assert.Contains(t, removed(recovery), otherLoad)
	assert.NotContains(t, removed(recovery), load)
	mock.units = []upsUnit{}
	empty := collectPlan(t, c, engine)
	assert.Contains(t, removed(empty), load)
	assert.Contains(t, removed(empty), watts)
	mock.units = []upsUnit{{name: "a", vars: map[string]string{varUpsStatus: "OB"}}}
	reappeared := collectPlan(t, c, engine)
	assert.NotEmpty(t, created(reappeared, "a", "upsd.ups_status"))
	assert.Empty(t, created(reappeared, "a", "upsd.ups_load"))
}

func TestCollector_ChartIDsSeparateUPSNamesFromMeasurementNames(t *testing.T) {
	// "usage_x" and "nominal_x" can also be formed from a chart ID suffix and the UPS name "x".
	names := []string{"x", "usage_x", "nominal_x"}
	var units []upsUnit
	for _, name := range names {
		unit := parityUnit()
		unit.name = name
		units = append(units, unit)
	}
	c := collectorWithConn(t, &mockUpsdConn{units: units})
	plan := collectPlan(t, c, newChartEngine(t, c))
	got := map[string][]string{}
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			got[a.Meta.Context] = append(got[a.Meta.Context], a.Labels["ups_name"])
		}
	}
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	for ctx := range charts {
		assert.ElementsMatch(t, names, got[ctx], ctx)
	}
}

func TestCollector_CheckRetainsFirstSeenUPS(t *testing.T) {
	unit := upsUnit{name: "lab", vars: map[string]string{varUpsLoad: "24", varDeviceModel: "probe model"}}
	c := collectorWithConn(t, &mockUpsdConn{units: []upsUnit{unit}})
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	delete(unit.vars, varUpsLoad)
	unit.vars[varUpsStatus] = "OL"
	delete(unit.vars, varDeviceModel)

	plan := collectPlan(t, c, newChartEngine(t, c))
	var loadID string
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Meta.Context == "upsd.ups_load" {
				loadID = a.ChartID
				assert.Equal(t, "probe model", a.Labels["device_model"])
			}
		case chartengine.UpdateChartAction:
			if a.ChartID == loadID {
				assert.Equal(t, []chartengine.UpdateDimensionValue{{Name: "load", IsEmpty: true}}, a.Values)
				return
			}
		}
	}
	t.Fatal("missing load chart update after successful detection")
}
