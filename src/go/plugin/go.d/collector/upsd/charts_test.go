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

// The fixture was captured from the V1 collector's charts and values for parityUnit.
func TestCollector_V1ChartParity(t *testing.T) {
	collr := newTestCollector(t, &mockUpsdConn{
		units: []upsUnit{parityUnit()},
	})

	plan := collectPlan(t, collr, newChartEngine(t, collr))
	collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})

	wantLabels := map[string]string{
		"ups_name":            "lab.ups",
		"battery_type":        "PbAc",
		"device_model":        "Model A",
		"device_serial":       "unit-1",
		"device_manufacturer": "Example",
		"device_type":         "ups",
	}
	charts := make(map[string]chartengine.CreateChartAction)
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	rows := make(map[string][]string)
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
				rows[chart.Context] = append(rows[chart.Context], fmt.Sprintf(
					"%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					chart.Context, chart.Family, chart.Title, chart.Type, chart.Units, chart.Priority, v.Name,
					d.Algorithm, d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64))
			}
		}
	}

	golden, err := os.ReadFile("testdata/v1-charts.tsv")
	require.NoError(t, err)
	_, records, _ := strings.Cut(strings.TrimSpace(string(golden)), "\n") // drop the header
	want := make(map[string][]string)
	for line := range strings.SplitSeq(records, "\n") {
		ctx, _, _ := strings.Cut(line, "\t")
		want[ctx] = append(want[ctx], line)
	}
	assert.Equal(t, want, rows)
}

// One planner across late readings, long gaps, failed polls and inventory changes, as the job runtime keeps it.
func TestCollector_ChartLifecycle(t *testing.T) {
	unit := upsUnit{
		name: "a",
		vars: map[string]string{varUpsStatus: "OL"},
	}
	other := upsUnit{
		name: "ab",
		vars: map[string]string{varUpsLoad: "0", varBatteryCharge: "90"},
	}
	conn := &mockUpsdConn{
		units: []upsUnit{unit, other},
	}
	collr := newTestCollector(t, conn)
	engine := newChartEngine(t, collr)

	first := collectPlan(t, collr, engine)
	require.Empty(t, createdChartID(first, "a", "upsd.ups_load"))
	// Battery charge and runtime are charted for every UPS, as gaps until it reports them.
	for context, dimension := range map[string]string{
		"upsd.ups_battery_charge":            "charge",
		"upsd.ups_battery_estimated_runtime": "runtime",
	} {
		chartID := createdChartID(first, "a", context)
		require.NotEmpty(t, chartID, context)
		assertChartValue(t, first, chartID, chartengine.UpdateDimensionValue{
			Name:    dimension,
			IsEmpty: true,
		})
	}
	otherLoad := createdChartID(first, "ab", "upsd.ups_load")
	require.NotEmpty(t, otherLoad)

	// A reading that appears later gets its chart then.
	unit.vars[varUpsLoad] = "22.5"
	unit.vars[varUpsRealPowerNominal] = "400"
	late := collectPlan(t, collr, engine)
	load := createdChartID(late, "a", "upsd.ups_load")
	power := createdChartID(late, "a", "upsd.ups_load_usage")
	require.NotEmpty(t, load)
	require.NotEmpty(t, power)
	assertChartValue(t, late, load, chartengine.UpdateDimensionValue{
		Name:    "load",
		Int64:   2250,
		Float64: 2250,
	})
	assertChartValue(t, late, power, chartengine.UpdateDimensionValue{
		Name:    "load_usage",
		Int64:   9000,
		Float64: 9000,
	})

	// A reading that disappears leaves gaps for longer than the chart expiry.
	delete(unit.vars, varUpsLoad)
	for range 12 {
		plan := collectPlan(t, collr, engine)
		assertChartValue(t, plan, load, chartengine.UpdateDimensionValue{
			Name:    "load",
			IsEmpty: true,
		})
		assertChartValue(t, plan, power, chartengine.UpdateDimensionValue{
			Name:    "load_usage",
			IsEmpty: true,
		})
	}

	// A failed or wholly unreadable poll leaves the published inventory and clocks alone.
	clear(unit.vars)
	conn.units = []upsUnit{unit}
	conn.errOnUpsUnits = true
	require.Error(t, collectCycle(t, collr))
	conn.errOnUpsUnits = false
	require.Error(t, collectCycle(t, collr))

	// The next usable poll retires the UPS that left the list.
	unit.vars[varUpsLoad] = "0"
	recovery := collectPlan(t, collr, engine)
	assertChartValue(t, recovery, load, chartengine.UpdateDimensionValue{
		Name: "load",
	})
	assert.Contains(t, removedChartIDs(recovery), otherLoad)
	assert.NotContains(t, removedChartIDs(recovery), load)

	// An empty list retires every UPS.
	conn.units = []upsUnit{}
	empty := collectPlan(t, collr, engine)
	assert.Contains(t, removedChartIDs(empty), load)
	assert.Contains(t, removedChartIDs(empty), power)

	// A UPS that comes back starts from what it reports now.
	conn.units = []upsUnit{{name: "a", vars: map[string]string{varUpsStatus: "OB"}}}
	reappeared := collectPlan(t, collr, engine)
	assert.NotEmpty(t, createdChartID(reappeared, "a", "upsd.ups_status"))
	assert.Empty(t, createdChartID(reappeared, "a", "upsd.ups_load"))
}

func TestCollector_ChartIDsDoNotCollideAcrossUPSNames(t *testing.T) {
	// "usage_x" and "nominal_x" are also chart ID suffixes ("_usage", "_nominal") followed by the UPS name "x".
	names := []string{"x", "usage_x", "nominal_x"}
	var units []upsUnit
	for _, name := range names {
		unit := parityUnit()
		unit.name = name
		units = append(units, unit)
	}
	collr := newTestCollector(t, &mockUpsdConn{
		units: units,
	})

	plan := collectPlan(t, collr, newChartEngine(t, collr))

	got := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			got[a.Meta.Context] = append(got[a.Meta.Context], a.Labels["ups_name"])
		}
	}
	charts, err := collecttest.ChartTemplateCharts(collr.ChartTemplateYAML())
	require.NoError(t, err)
	for ctx := range charts {
		assert.ElementsMatch(t, names, got[ctx], ctx)
	}
}

func TestCollector_CheckKeepsChartsForFirstCollection(t *testing.T) {
	unit := upsUnit{
		name: "lab",
		vars: map[string]string{varUpsLoad: "24", varDeviceModel: "probe model"},
	}
	collr := newTestCollector(t, &mockUpsdConn{
		units: []upsUnit{unit},
	})

	require.NoError(t, collr.Check(t.Context()))
	assert.Zero(t, collr.MetricStore().Read().CollectMeta().LastSuccessSeq, "Check must not commit metrics")

	delete(unit.vars, varUpsLoad)
	delete(unit.vars, varDeviceModel)
	unit.vars[varUpsStatus] = "OL"
	plan := collectPlan(t, collr, newChartEngine(t, collr))

	load := createdChartID(plan, "lab", "upsd.ups_load")
	require.NotEmpty(t, load, "the load seen during Check has a chart")
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.ChartID == load {
			assert.Equal(t, "probe model", a.Labels["device_model"])
		}
	}
	assertChartValue(t, plan, load, chartengine.UpdateDimensionValue{
		Name:    "load",
		IsEmpty: true,
	})
}

func newChartEngine(t *testing.T, collr *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(collr.ChartTemplateYAML()), 1))
	return engine
}

// collectPlan runs one successful cycle and commits the engine's plan for it.
func collectPlan(t *testing.T, collr *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t, collr))
	attempt, err := engine.PreparePlan(collr.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

// createdChartID returns the ID of the chart the plan creates for the UPS and context, or "".
func createdChartID(plan chartengine.Plan, ups, context string) string {
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["ups_name"] == ups &&
			a.Meta.Context == context {
			return a.ChartID
		}
	}
	return ""
}

func removedChartIDs(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

func assertChartValue(t *testing.T, plan chartengine.Plan, chartID string, want chartengine.UpdateDimensionValue) {
	t.Helper()
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && a.ChartID == chartID {
			assert.Equal(t, []chartengine.UpdateDimensionValue{want}, a.Values)
			return
		}
	}
	t.Errorf("no update for chart %s", chartID)
}

// parityUnit reports every reading the charts show, with values that exercise truncation to hundredths.
func parityUnit() upsUnit {
	return upsUnit{
		name: "lab.ups",
		vars: map[string]string{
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
		},
	}
}
