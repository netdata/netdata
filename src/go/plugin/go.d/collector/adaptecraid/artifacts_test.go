// SPDX-License-Identifier: GPL-3.0-or-later

package adaptecraid

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/adaptec_raid.conf")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The alerts look up how often a device was ok, so their unit is not the unit of the health charts. Compare the
	// rest of each alert with the documented metrics.
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	units := make(map[string]string)
	for _, metric := range module.Metrics {
		units[metric.Name] = metric.Unit
	}
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		if strings.Contains(alert.Lookup, " percentage ") {
			alerts[i].Units = units[alert.On]
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

func TestMetadataDocumentsChartLabels(t *testing.T) {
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
	require.NoError(t, yaml.Unmarshal(readFile(t, "metadata.yaml"), &metadata))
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

	c := newTestCollector(&fakeArcconf{
		logical:  []byte(logicalDeviceReport(0, "Optimal")),
		physical: []byte(physicalDeviceReport(0, "Online") + "Temperature : 42 C/ 107 F\n"),
	})
	created := make(map[string][]string)
	for context, charts := range createdCharts(collectPlan(t, c, newTestEngine(t, c))) {
		created[context] = slices.Sorted(maps.Keys(charts[0]))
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
	creator, ok := collectorapi.DefaultRegistry.Lookup("adaptec_raid")
	require.True(t, ok)
	want := New().Config
	want.UpdateEvery = creator.Defaults.UpdateEvery
	assert.Equal(t, want, fromSchema)
}
