// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/mssql.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, stateSetStates(t))
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// Health writes the unit of the percentage chart as "%" and counts deadlocks over the lookup window.
	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		switch {
		case alerts[i].On == "mssql.worker_threads":
			alerts[i].Units = "threads" // a share of the limit, calculated from a chart of threads
		case alerts[i].Units == "%":
			alerts[i].Units = "percentage"
		case alerts[i].Units == "deadlocks":
			alerts[i].Units = "deadlocks/s"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

// stateSetStates returns the states of every stateset that a full collection writes.
func stateSetStates(t *testing.T) map[string][]string {
	t.Helper()
	c, m := mockCollector(t)
	expectHadrEnabled(m, 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	states := make(map[string][]string)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(metric string, labels metrix.LabelView, _ float64) {
			if state, ok := labels.Get(metric); ok {
				states[metric] = append(states[metric], state)
			}
		})
	return states
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	want := New().Config
	// The form names the provider the constructor leaves empty; both mean no cloud authentication.
	want.CloudAuth.Provider = want.CloudAuth.ProviderName()
	// A Function resolves the options the constructor leaves empty when it runs.
	collecttest.AssertConfigSchemaDefaults(t, Creator(NewSessionHistory()), want, "functions")
}
