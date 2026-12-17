// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	for _, id := range []string{"collector-go.d.plugin-apache", "collector-go.d.plugin-httpd"} {
		module, err := collecttest.DecodeMetadataModule(metadata, id)
		require.NoError(t, err)
		assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil), id)
	}
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// The form submits every schema default, so each one must decode to the constructor's value.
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
	require.NotEmpty(t, defaults)
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var got Config
	require.NoError(t, json.Unmarshal(data, &got))

	// The framework sets these two in every job before the collector decodes it.
	want := New().Config
	want.UpdateEvery = collectorapi.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	assert.Equal(t, want, got)
}
