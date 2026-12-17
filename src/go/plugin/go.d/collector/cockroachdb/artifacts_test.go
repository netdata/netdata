// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/cockroachdb.conf")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		switch {
		case alerts[i].Name == "cockroachdb_open_file_descriptors_limit":
			alerts[i].Units = "fd" // a share of the limit, calculated from a chart of descriptors
		case alerts[i].Units == "%":
			alerts[i].Units = "percentage"
		case alerts[i].Units == "num":
			alerts[i].Units = "ranges"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

// The form submits every schema default, so each one must decode to the constructor's value.
func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema map[string]any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))
	defaults := schemaDefaults(schema.JSONSchema)
	require.Contains(t, defaults, "url")
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var got Config
	require.NoError(t, json.Unmarshal(data, &got))

	// The framework sets these two in every job before the collector decodes it.
	want := New().Config
	creator, ok := collectorapi.DefaultRegistry.Lookup("cockroachdb")
	require.True(t, ok)
	want.UpdateEvery = creator.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	assert.Equal(t, want, got)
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
