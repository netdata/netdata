// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/adaptec_raid.conf")

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)

	// A percentage lookup derives its own unit. Check the underlying dimensions
	// against the source chart in its native unit.
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	units := make(map[string]string)
	for _, metric := range module.Metrics {
		units[metric.Name] = metric.Unit
	}
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		if alert.Units == "%" && strings.Contains(alert.Lookup, "percentage") {
			alerts[i].Units = units[alert.On]
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		}))
}

func TestCollector_ChartLifecycle(t *testing.T) {
	const ld = "Logical Device number 0\nLogical Device name : volume\nRAID level : 5\nStatus of Logical Device : Optimal\n"
	const pd = "Device #0\nState : Online\nReported Location : bay 1\nVendor : ATA\nModel : disk\n"
	const sensors = "Temperature : 42 C/ 107 F\nS.M.A.R.T. warnings : 7\n"
	exec := &mockArcconfExec{
		ldData: []byte(ld),
		pdData: []byte(pd + sensors),
	}
	c := New()
	c.exec = exec
	require.NoError(t, c.Check(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	collect := func() chartengine.Plan {
		t.Helper()
		require.NoError(t, collectCycle(t.Context(), c))
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}

	// Neither optional reading is available at the first scheduled poll.
	exec.ldData = []byte("Logical Device number 0\nStatus of Logical Device : Optimal")
	exec.pdData = []byte("Device #0\nState : Online\nTemperature :\nS.M.A.R.T. warnings : unknown")
	first := collect()
	templates, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	var contexts []string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			contexts = append(contexts, a.Meta.Context)
			if _, logical := a.Labels["ld_number"]; logical {
				assert.Equal(t, map[string]string{"ld_number": "0", "ld_name": "volume", "raid_level": "5"}, a.Labels)
			} else {
				assert.Equal(t, map[string]string{
					"pd_number": "0", "location": "bay 1", "vendor": "ATA", "model": "disk",
				}, a.Labels)
			}
		}
	}
	for context := range templates {
		assert.Contains(t, contexts, context)
	}
	firstValues := chartValues(first)
	require.NotEmpty(t, firstValues)

	// Other devices keep both reports valid while the original devices are
	// absent longer than the default chart expiry and series retention.
	exec.ldData = []byte("Logical Device number 1\nStatus of Logical Device : Optimal")
	exec.pdData = []byte("Device #1\nState : Ready\nTemperature : Not Supported")
	for range 12 {
		plan := collect()
		values := chartValues(plan)
		for id := range firstValues {
			require.NotEmpty(t, values[id], id)
			for _, v := range values[id] {
				assert.True(t, v.IsEmpty, id)
			}
		}
	}

	exec.ldData = []byte(ld)
	exec.pdData = []byte(pd + sensors + "Device #1\nState : Ready\nTemperature : 33 C")
	recovered := collect()
	for _, action := range recovered.Actions {
		switch action.(type) {
		case chartengine.CreateChartAction, chartengine.RemoveChartAction, chartengine.UpdateChartLabelsAction:
			t.Errorf("unexpected chart change on recovery: %v", action)
		}
	}
	var measured []int64
	lastValues := chartValues(recovered)
	for id := range firstValues {
		require.NotEmpty(t, lastValues[id], id)
		require.Len(t, firstValues[id], len(lastValues[id]))
		for i, v := range lastValues[id] {
			if v.Int64 == 42 || v.Int64 == 7 {
				assert.True(t, firstValues[id][i].IsEmpty, id)
			}
			assert.False(t, v.IsEmpty)
			measured = append(measured, v.Int64)
		}
	}
	assert.Contains(t, measured, int64(42))
	assert.Contains(t, measured, int64(7))
}

func chartValues(plan chartengine.Plan) map[string][]chartengine.UpdateDimensionValue {
	values := make(map[string][]chartengine.UpdateDimensionValue)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			values[a.ChartID] = a.Values
		}
	}
	return values
}
