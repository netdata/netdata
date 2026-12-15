// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"encoding/json"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// The template repeats a context for every lock and commit type, which the template checks of collecttest do not
// accept, so the metadata is compared with the charts of a replica set member and a mongos: together they have all.
func TestMetadataDocumentsCharts(t *testing.T) {
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)
	scopeLabels := metadataScopeLabels(t, data)
	scopes := make(map[string]string) // by context
	for _, metric := range module.Metrics {
		scopes[metric.Name] = metric.Scope
	}

	charts := make(map[string]charttpl.Chart) // by context
	for _, conn := range []*mockConn{newMockReplicaSet(), newMockMongos()} {
		collr := newTestCollector(t, conn)
		plan := collectPlan(t, collr, newChartEngine(t, collr))

		dimensions := make(map[string][]charttpl.Dimension) // by chart ID
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateDimensionAction); ok {
				dimensions[a.ChartID] = append(dimensions[a.ChartID], charttpl.Dimension{
					Name: a.Name,
				})
			}
		}
		for _, action := range plan.Actions {
			a, ok := action.(chartengine.CreateChartAction)
			if !ok {
				continue
			}
			chart := charttpl.Chart{
				Title:      a.Meta.Title,
				Units:      a.Meta.Units,
				Type:       string(a.Meta.Type),
				Dimensions: dimensions[a.ChartID],
			}
			if a.Labels["lock_type"] != "" {
				// The title names the type of the lock first: "Global lock acquisitions".
				_, rest, _ := strings.Cut(chart.Title, "lock ")
				chart.Title = "Lock " + rest
			}
			if known, ok := charts[a.Meta.Context]; ok {
				assert.Equal(t, known, chart, a.ChartID)
			}
			charts[a.Meta.Context] = chart
			assert.ElementsMatch(t, scopeLabels[scopes[a.Meta.Context]], slices.Collect(maps.Keys(a.Labels)), a.ChartID)
		}
	}

	assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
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

// metadataScopeLabels returns the documented label names of each metric scope.
func metadataScopeLabels(t *testing.T, metadata []byte) map[string][]string {
	t.Helper()
	var doc struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Name   string
					Labels []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(metadata, &doc))
	require.Len(t, doc.Modules, 1)
	labels := make(map[string][]string)
	for _, scope := range doc.Modules[0].Metrics.Scopes {
		for _, label := range scope.Labels {
			labels[scope.Name] = append(labels[scope.Name], label.Name)
		}
	}
	return labels
}
