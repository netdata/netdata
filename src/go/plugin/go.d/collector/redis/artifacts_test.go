// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/redis.conf")
	require.NoError(t, err)

	const moduleID = "collector-go.d.plugin-redis"
	module, err := collecttest.DecodeMetadataModule(metadata, moduleID)
	require.NoError(t, err)
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	charts, err := collecttest.ChartTemplateCharts(template)
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, map[string][]string{
		"master_link_status": masterLinkStates,
	}))

	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		// Health reports a count over the lookup window and a boolean save result.
		switch alert.Units {
		case "connections":
			alerts[i].Units = "connections/s"
		case "ok/failed":
			alerts[i].Units = "status"
		}
	}
	assert.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		}))

	creator, ok := collectorapi.DefaultRegistry.Lookup("redis")
	require.True(t, ok)
	c := New()
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.closeClient())
	c.setClient(&mockClient{})
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		ModuleID:      moduleID,
		Module:        "redis",
		Methods:       creator.SharedFunctions(),
		Handler:       c.funcRouter,
		JobSelectable: true,
	})

	collecttest.AssertConfigSchemaMatchesMetadata(t, "config_schema.json", "metadata.yaml")
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form turns on retries for the jobs it creates. Jobs from files retry only when they ask for it.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["redis"], New().Config, "autodetection_retry")
}
