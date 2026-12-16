// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/portcheck.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The alerts look up how often a status was active, so their units are not the unit of the status chart. Compare
	// their lookups and expressions with the documented metrics in the unit of the source chart.
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		if strings.Contains(alert.Lookup, " percentage ") {
			alerts[i].Units = "boolean"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		} `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))

	defaults := make(map[string]any)
	for name, property := range schema.JSONSchema.Properties {
		if property.Default != nil {
			defaults[name] = property.Default
		}
	}
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	// The framework sets update_every and autodetection_retry in every job config before the collector decodes it.
	creator, ok := collectorapi.DefaultRegistry.Lookup("portcheck")
	require.True(t, ok)
	want := New().Config
	want.UpdateEvery = creator.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	assert.Equal(t, want, fromSchema)
}
