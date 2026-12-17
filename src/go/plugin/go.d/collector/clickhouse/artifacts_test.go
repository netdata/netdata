// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	health, err := os.ReadFile("../../../../../health/health.d/clickhouse.conf")
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	for i, a := range alerts {
		// Health labels counts by their outcome, and sums rates over the lookup window.
		switch a.Units {
		case "preempted_queries":
			alerts[i].Units = "queries"
		case "readonly_tables":
			alerts[i].Units = "tables"
		case "rejected_inserts", "delayed_inserts":
			alerts[i].Units = "inserts/s"
		case "failures":
			alerts[i].Units = "fails/s"
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema struct {
			Properties map[string]any `json:"properties"`
		} `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))
	data, err := json.Marshal(schemaDefaults(schema.JSONSchema.Properties))
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	// The framework sets update_every and autodetection_retry in every job config before the collector decodes it.
	want := New().Config
	want.UpdateEvery = collectorapi.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	assert.Equal(t, want, fromSchema)
}

// schemaDefaults returns the defaults of the properties, nested ones included.
func schemaDefaults(properties map[string]any) map[string]any {
	defaults := make(map[string]any)
	for name, value := range properties {
		property := value.(map[string]any)
		if nested, ok := property["properties"].(map[string]any); ok {
			if values := schemaDefaults(nested); len(values) > 0 {
				defaults[name] = values
			}
			continue
		}
		if value, ok := property["default"]; ok {
			defaults[name] = value
		}
	}
	return defaults
}
