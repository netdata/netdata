// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"bytes"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartLabels(t *testing.T) {
	c := newTestCollector(&fakeMegaCLI{
		adapters: append(adapterReport(1), withoutWWN(adapterReport(2))...),
		bbus:     bbuReport(1),
	})
	labels := make(map[string]map[string]string)
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			labels[fmt.Sprint(a.Labels)] = a.Labels
		}
	}
	assert.ElementsMatch(t, []map[string]string{
		{
			"adapter_number": "1",
		},
		{
			"wwn":            "disk1",
			"adapter_number": "1",
			"slot_number":    "2",
			"drive_position": "DiskGroup: 0, Span: 0, Arm: 3",
			"drive_type":     "SAS",
		},
		{
			"adapter_number": "2",
		},
		{
			"adapter_number":   "2",
			"enclosure_number": "32",
			"slot_number":      "2",
			"drive_position":   "DiskGroup: 0, Span: 0, Arm: 3",
			"drive_type":       "SAS",
		},
		{
			"adapter_number": "1",
			"battery_type":   "iBBU08",
		},
	}, slices.Collect(maps.Values(labels)))
}

// MegaCLI reports error totals. A chart in units per second must turn them into a rate.
func TestCollector_RateCharts(t *testing.T) {
	c := newTestCollector(&fakeMegaCLI{
		adapters: append(adapterReport(1), withoutWWN(adapterReport(2))...),
		bbus:     bbuReport(1),
	})
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		if a, ok := action.(chartengine.CreateDimensionAction); ok {
			isRate := strings.HasSuffix(a.ChartMeta.Units, "/s")
			assert.Equal(t, isRate, a.Algorithm == chartengine.AlgorithmIncremental, "%s/%s", a.ChartID, a.Name)
		}
	}
}

// A chart with one dimension shows the metric that its context is named after.
func TestCollector_SingleDimensionCharts(t *testing.T) {
	c := newTestCollector(&fakeMegaCLI{
		adapters: adapterReport(1),
		bbus:     bbuReport(1),
	})
	want, got := make(map[string]float64), make(map[string]float64) // by metric
	for chartContext, values := range chartValues(collectPlan(t, c, newTestEngine(t, c))) {
		if len(values) == 1 {
			metric := strings.TrimPrefix(chartContext, "megacli.")
			got[metric] = slices.Collect(maps.Values(values))[0]
		}
	}
	for _, readings := range deviceReadings(c) {
		for metric, value := range readings {
			if !strings.HasPrefix(metric, "adapter_health_") {
				want[metric] = value
			}
		}
	}
	assert.Equal(t, want, got)
}

// Hardware keeps its charts until the job stops, with gaps while MegaCLI does not report it.
func TestCollector_ChartLifecycle(t *testing.T) {
	cli := &fakeMegaCLI{}
	c := newTestCollector(cli)
	report := func(adapters ...int) {
		cli.adapters, cli.bbus = nil, nil
		for _, number := range adapters {
			cli.adapters = append(cli.adapters, adapterReport(number)...)
			cli.bbus = append(cli.bbus, bbuReport(number)...)
		}
	}

	report(0, 1)
	require.NoError(t, c.Check(t.Context()))
	engine := newTestEngine(t, c)

	// Adapter 1 disappears between detection and the first collection.
	report(0)
	first := collectPlan(t, c, engine)
	wantGaps := make(map[string]bool) // by chart ID
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			wantGaps[a.ChartID] = a.Labels["adapter_number"] == "1"
		}
	}
	require.Contains(t, slices.Collect(maps.Values(wantGaps)), true)
	assert.Equal(t, wantGaps, updatedCharts(t, first))

	// Longer than both chart expiry and the store's series retention.
	for range 12 {
		assert.Equal(t, wantGaps, updatedCharts(t, collectPlan(t, c, engine)))
	}

	// It returns with its drive in another slot. The drive keeps its first labels.
	report(0, 1)
	cli.adapters = bytes.ReplaceAll(cli.adapters, []byte("Slot Number: 2"), []byte("Slot Number: 5"))
	for id := range wantGaps {
		wantGaps[id] = false
	}
	assert.Equal(t, wantGaps, updatedCharts(t, collectPlan(t, c, engine)))
}

// updatedCharts returns whether the update of each chart is a gap. It fails the test if the plan
// removes or relabels a chart.
func updatedCharts(t *testing.T, plan chartengine.Plan) map[string]bool {
	t.Helper()
	gaps := make(map[string]bool)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.UpdateChartAction:
			gaps[a.ChartID] = a.Values[0].IsEmpty
			for _, value := range a.Values {
				assert.Equal(t, gaps[a.ChartID], value.IsEmpty, "%s/%s", a.ChartID, value.Name)
			}
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction, chartengine.UpdateChartLabelsAction:
			t.Errorf("unexpected chart change: %+v", a)
		}
	}
	return gaps
}

// chartValues returns the values of new charts by context and dimension.
func chartValues(plan chartengine.Plan) map[string]map[string]float64 {
	contexts := make(map[string]string) // by chart ID
	values := make(map[string]map[string]float64)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			contexts[a.ChartID] = a.Meta.Context
		case chartengine.UpdateChartAction:
			dimensions := make(map[string]float64)
			for _, value := range a.Values {
				switch {
				case value.IsEmpty:
					dimensions[value.Name] = gap
				case value.IsFloat:
					dimensions[value.Name] = value.Float64
				default:
					dimensions[value.Name] = float64(value.Int64)
				}
			}
			values[contexts[a.ChartID]] = dimensions
		}
	}
	return values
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
	require.NoError(t, collectCycle(t.Context(), t, c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func adapterReport(adapter int) []byte {
	return fmt.Appendf(nil, `Adapter #%[1]d
State               : Optimal
PD: 0 Information
Enclosure Device ID: 32
Slot Number: 2
Drive's position: DiskGroup: 0, Span: 0, Arm: 3
WWN: disk%[1]d
Media Error Count: 3
Predictive Failure Count: 7
PD Type: SAS
`, adapter)
}

// withoutWWN turns a report into that of an old MegaCLI version.
func withoutWWN(report []byte) []byte {
	return regexp.MustCompile(`(?m)^WWN:.*\n`).ReplaceAll(report, nil)
}

func bbuReport(adapter int) []byte {
	return fmt.Appendf(nil, `BBU status for Adapter: %[1]d
BatteryType: iBBU08
Temperature: 33 C
BBU Capacity Info for Adapter: %[1]d
  Relative State of Charge: 71 %%
  Full Charge Capacity: 1365 mAh
  Cycle Count: 4
BBU Design Info for Adapter: %[1]d
  Design Capacity: 1530 mAh
`, adapter)
}
