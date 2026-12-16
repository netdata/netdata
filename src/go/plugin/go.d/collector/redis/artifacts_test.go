// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"encoding/json"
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

// The form submits every schema default, so a default that differs from the constructor's would change the job.
func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema map[string]any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))
	defaults := schemaDefaults(schema.JSONSchema)
	require.Contains(t, defaults, "address")
	// The form turns on retries for the jobs it creates. Jobs from files retry only when they ask for it.
	delete(defaults, "autodetection_retry")
	data, err := json.Marshal(defaults)
	require.NoError(t, err)

	var fromForm Config
	require.NoError(t, json.Unmarshal(data, &fromForm))

	want := New().Config
	want.UpdateEvery = collectorapi.UpdateEvery
	assert.Equal(t, want, fromForm)
}

// schemaDefaults returns the defaults of an object schema's properties, nested objects included.
func schemaDefaults(object map[string]any) map[string]any {
	defaults := map[string]any{}
	properties, _ := object["properties"].(map[string]any)
	for name, raw := range properties {
		property, _ := raw.(map[string]any)
		if value, ok := property["default"]; ok {
			defaults[name] = value
		} else if nested := schemaDefaults(property); len(nested) > 0 {
			defaults[name] = nested
		}
	}
	return defaults
}
