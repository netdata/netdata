// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"bytes"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartLabels(t *testing.T) {
	controller := map[string]string{
		"controller_number": "0",
		"model":             "MegaRAID 9361-8i",
		"driver_name":       "megaraid_sas",
	}
	bbu := map[string]string{
		"controller_number": "0",
		"bbu_number":        "0",
		"model":             "iBBU08",
	}
	drive := func(enclosure, slot string) map[string]string {
		return map[string]string{
			"controller_number": "0",
			"wwn":               "drive1",
			"enclosure_number":  enclosure,
			"slot_number":       slot,
			"media_type":        "SSD",
		}
	}

	for name, tc := range map[string]struct {
		enclosureSlot string
		wantDrive     map[string]string
	}{
		"drive in an enclosure": {
			enclosureSlot: "252:0",
			wantDrive:     drive("252", "0"),
		},
		"drive without an enclosure": {
			enclosureSlot: " :0",
			wantDrive:     drive(" ", "0"),
		},
		"unknown drive location": {
			enclosureSlot: "0",
			wantDrive:     drive("", ""),
		},
	} {
		t.Run(name, func(t *testing.T) {
			drives := output(drivesReply(0, "drive1"))
			c := newTestCollector(&fakeStorCLI{
				controllers: output(megaRAIDReply(0)),
				drives:      bytes.ReplaceAll(drives, []byte(`"252:0"`), []byte(`"`+tc.enclosureSlot+`"`)),
			})
			for chartContext, labels := range chartLabels(collectPlan(t, c, newTestEngine(t, c))) {
				want := controller
				switch {
				case strings.HasPrefix(chartContext, "storcli.phys_drive_"):
					want = tc.wantDrive
				case strings.HasPrefix(chartContext, "storcli.bbu_"):
					want = bbu
				}
				assert.Equal(t, want, labels, chartContext)
			}
		})
	}
}

func TestCollector_ChartValues(t *testing.T) {
	want := map[string]map[string]float64{
		"storcli.phys_drive_errors": {
			"media": 3,
			"other": 5,
		},
		"storcli.phys_drive_predictive_failures": {
			"predictive_failures": 7,
		},
		"storcli.phys_drive_smart_alert_status": {
			"active":   1,
			"inactive": 0,
		},
		"storcli.phys_drive_temperature": {
			"temperature": 28,
		},
		"storcli.bbu_temperature": {
			"temperature": 34,
		},
		"storcli.controller_roc_temperature": {
			"temperature": 44,
		},
	}

	got := make(map[string]map[string]float64)
	for _, cli := range []*fakeStorCLI{
		{
			controllers: output(megaRAIDReply(0)),
			drives:      output(drivesReply(0, "drive1")),
		},
		{
			controllers: output(sasReply(0)),
		},
	} {
		c := newTestCollector(cli)
		for chartContext, values := range chartValues(collectPlan(t, c, newTestEngine(t, c))) {
			// TestCollector_ControllerStatus covers the status charts.
			if !strings.HasPrefix(chartContext, "storcli.controller_") ||
				strings.HasSuffix(chartContext, "_temperature") {
				got[chartContext] = values
			}
		}
	}
	assert.Equal(t, want, got)
}

// StorCLI reports error totals. A chart in units per second must turn them into a rate.
func TestCollector_RateCharts(t *testing.T) {
	c := newTestCollector(&fakeStorCLI{
		controllers: output(megaRAIDReply(0)),
		drives:      output(drivesReply(0, "drive1")),
	})
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		if a, ok := action.(chartengine.CreateDimensionAction); ok {
			isRate := strings.HasSuffix(a.ChartMeta.Units, "/s")
			assert.Equal(t, isRate, a.Algorithm == chartengine.AlgorithmIncremental, "%s/%s", a.ChartID, a.Name)
		}
	}
}

// Hardware keeps its charts until the job stops, with gaps while StorCLI does not report it.
func TestCollector_ChartLifecycle(t *testing.T) {
	cli := &fakeStorCLI{}
	c := newTestCollector(cli)
	bothControllers := func() {
		cli.controllers = output(megaRAIDReply(0), megaRAIDReply(1))
		cli.drives = output(drivesReply(0, "drive1"), drivesReply(1, "drive2"))
	}

	bothControllers()
	require.NoError(t, c.Check(t.Context()))
	engine := newTestEngine(t, c)

	// Controller 1 disappears between detection and the first collection.
	cli.controllers = output(megaRAIDReply(0))
	cli.drives = output(drivesReply(0, "drive1"))
	first := collectPlan(t, c, engine)
	wantGaps := make(map[string]bool) // by chart ID
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			wantGaps[a.ChartID] = a.Labels["controller_number"] == "1"
		}
	}
	require.Contains(t, slices.Collect(maps.Values(wantGaps)), true)
	assert.Equal(t, wantGaps, updatedCharts(t, first))

	// Longer than both chart expiry and the store's series retention.
	for range 12 {
		assert.Equal(t, wantGaps, updatedCharts(t, collectPlan(t, c, engine)))
	}

	// It returns with its drive in another slot. The drive keeps its first labels.
	bothControllers()
	cli.drives = bytes.ReplaceAll(cli.drives, []byte(`"252:0"`), []byte(`"252:9"`))
	for id := range wantGaps {
		wantGaps[id] = false
	}
	assert.Equal(t, wantGaps, updatedCharts(t, collectPlan(t, c, engine)))
}

// updatedCharts returns whether the update of each chart is a gap. It fails the test if the plan removes or relabels
// a chart.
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

// chartLabels returns the labels of new charts by context.
func chartLabels(plan chartengine.Plan) map[string]map[string]string {
	labels := make(map[string]map[string]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			labels[a.Meta.Context] = a.Labels
		}
	}
	return labels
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
