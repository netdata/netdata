// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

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
	health, err := os.ReadFile("../../../../../health/health.d/megacli.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The check compares the units of an alert with its source chart. These alerts show the result
	// of their lookup instead: a share of healthy samples or a sum of errors. "percent" is only
	// another spelling.
	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		switch alerts[i].Units {
		case "%":
			alerts[i].Units = "state"
		case "media errors":
			alerts[i].Units = "errors/s"
		case "failures":
			alerts[i].Units = "failures/s"
		case "percent":
			alerts[i].Units = "percentage"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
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

	c := newTestCollector(&fakeMegaCLI{
		adapters: append(adapterReport(1), withoutWWN(adapterReport(2))...),
		bbus:     bbuReport(1),
	})
	created := make(map[string][]string)
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			labels := slices.AppendSeq(created[a.Meta.Context], maps.Keys(a.Labels))
			slices.Sort(labels)
			created[a.Meta.Context] = slices.Compact(labels)
		}
	}
	assert.Equal(t, documented, created)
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

	// The framework sets update_every in every job config before the collector decodes it.
	creator, ok := collectorapi.DefaultRegistry.Lookup("megacli")
	require.True(t, ok)
	want := New().Config
	want.UpdateEvery = creator.Defaults.UpdateEvery
	assert.Equal(t, want, fromSchema)
}
