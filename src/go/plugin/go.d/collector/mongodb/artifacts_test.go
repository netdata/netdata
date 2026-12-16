// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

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

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	resolver := struct {
		JSONSchema struct {
			Properties map[string]any `json:"properties"`
		} `json:"jsonSchema"`
	}{}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &resolver))
	data, err := json.Marshal(schemaDefaults(resolver.JSONSchema.Properties))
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
