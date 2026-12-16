// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"bytes"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/megacli.conf")
	require.NoError(t, err)

	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)

	// Lookups report the percentage of healthy samples or summed errors.
	// Compare their dimension references in the units of the source charts.
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		switch alert.Units {
		case "%":
			alerts[i].Units = "state"
		case "media errors":
			alerts[i].Units = "errors/s"
		case "failures":
			alerts[i].Units = "failures/s"
		case "percent":
			alerts[i].Units = "percentage"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{ChartTemplate: template}))
}

func TestCollector_ChartLifecycle(t *testing.T) {
	exec := &mockMegaCli{drives: dataPhysDrivesInfo, bbu: dataBBUInfoRecent}
	c := New()
	c.exec = exec
	require.NoError(t, c.Check(t.Context()))
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	// Lose the drives and capacity between detection and the first collection.
	exec.drives = dataPhysDrivesInfoNoDrives
	exec.bbu = bytes.ReplaceAll(dataBBUInfoRecent, []byte("1530 mAh"), []byte("N/A"))
	plan := collectPlan(t, c, engine)
	templates, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	created := make(map[string]bool)
	seen := make(map[string]bool)
	driveIDs := make(map[string]bool)
	var checkedDrive bool
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			seen[a.Meta.Context] = true
			_, battery := a.Labels["battery_type"]
			created[a.ChartID] = !battery || templates[a.Meta.Context].Dimensions[0].Selector == "bbu_capacity_degradation"
			assert.NotContains(t, a.Labels, "measure_field")
			assert.Equal(t, "0", a.Labels["adapter_number"])
			if battery {
				assert.Equal(t, "iBBU08", a.Labels["battery_type"])
			}
			if _, drive := a.Labels["wwn"]; drive {
				driveIDs[a.ChartID] = true
			}
			if a.Labels["wwn"] == "5002538c00019b96" {
				checkedDrive = true
				assert.Equal(t, map[string]string{
					"wwn": "5002538c00019b96", "adapter_number": "0", "slot_number": "2",
					"drive_type": "SATA", "drive_position": "DiskGroup: 0, Span: 0, Arm: 1",
				}, a.Labels)
			}
		case chartengine.CreateDimensionAction:
			// The drive commands return cumulative totals. Both alerts consume rates.
			if driveIDs[a.ChartID] {
				assert.Equal(t, chartengine.AlgorithmIncremental, a.Algorithm)
			}
		}
	}
	require.True(t, checkedDrive)
	for ctx := range templates {
		assert.True(t, seen[ctx], ctx)
	}
	require.NotEmpty(t, created)
	assertGaps(t, plan, created)

	// Keep the same planner beyond both default chart expiry and store retention.
	for range 12 {
		assertGaps(t, collectPlan(t, c, engine), created)
	}

	exec.drives = dataPhysDrivesInfo
	exec.bbu = dataBBUInfoOld
	for id := range created {
		created[id] = false
	}
	assertGaps(t, collectPlan(t, c, engine), created)
}

func assertGaps(t *testing.T, plan chartengine.Plan, want map[string]bool) {
	t.Helper()
	got := make(map[string]bool)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.UpdateChartAction:
			for _, value := range a.Values {
				assert.Equal(t, want[a.ChartID], value.IsEmpty, "%s/%s", a.ChartID, value.Name)
				got[a.ChartID] = value.IsEmpty
			}
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction, chartengine.UpdateChartLabelsAction:
			t.Errorf("unexpected lifecycle action: %+v", a)
		}
	}
	assert.Equal(t, want, got)
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t, c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
