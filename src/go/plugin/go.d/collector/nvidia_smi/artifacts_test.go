// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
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

func TestMetadataDocumentsChartLabels(t *testing.T) {
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	var metadata struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels  []struct{ Name string }
					Metrics []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(data, &metadata))
	require.Len(t, metadata.Modules, 1)
	documented := make(map[string][]string) // label names by context
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		for _, metric := range scope.Metrics {
			for _, label := range scope.Labels {
				documented[metric.Name] = append(documented[metric.Name], label.Name)
			}
			slices.Sort(documented[metric.Name])
		}
	}

	c := newTestCollector(&fakeSMI{
		data: dataXMLA100SXM4MIG,
	})
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			context := create.Meta.Context
			assert.Equal(t, documented[context], slices.Sorted(maps.Keys(create.Labels)), context)
		}
	}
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
	creator, ok := collectorapi.DefaultRegistry.Lookup("nvidia_smi")
	require.True(t, ok)
	want := New().Config
	want.UpdateEvery = creator.Defaults.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	want.LoopMode = true // The form shows one default for all platforms. Windows ignores the option.
	assert.Equal(t, want, fromSchema)
}
