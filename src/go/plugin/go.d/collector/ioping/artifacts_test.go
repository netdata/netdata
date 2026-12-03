// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	read := func(path string) []byte { data, err := os.ReadFile(path); require.NoError(t, err); return data }

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata := read("metadata.yaml")
	health := read("../../../../../health/health.d/ioping.conf")
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)

	// The health file also holds the standalone ioping.plugin alert, so check the alerts of each documented context.
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	for _, metric := range module.Metrics {
		opts := collecttest.HealthAlertsCheck{
			ContextPrefix: metric.Name,
		}
		collecttest.AssertHealthAlertsTargetChartTemplateWith(t, health, chartTemplateYAML, opts)
		collecttest.AssertHealthAlertsMatchMetadataWith(t, health, metadata, opts)
	}

	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// The DynCfg form submits every schema default, so each one must decode to the constructor's value.
func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		} `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))

	defaults := map[string]any{}
	for name, prop := range schema.JSONSchema.Properties {
		if prop.Default != nil {
			defaults[name] = prop.Default
		}
	}
	require.NotEmpty(t, defaults)
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	assert.Equal(t, New().Config, fromSchema)
}
