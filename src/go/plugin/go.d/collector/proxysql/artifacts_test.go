// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/proxysql.conf")
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadataWith(
		t,
		health,
		metadata,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		},
	)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["proxysql"], New().Config)
}

func TestConfigSchemaMatchesMetadata(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(
		t,
		"config_schema.json",
		"metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		},
	)
}

// Check the labels the planner actually promotes, including single-dimension measure sets.
func assertDocumentedLabels(t *testing.T, plan chartengine.Plan) {
	t.Helper()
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
	documented := make(map[string][]string)
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		var labels []string
		for _, label := range scope.Labels {
			labels = append(labels, label.Name)
		}
		for _, metric := range scope.Metrics {
			documented[metric.Name] = labels
		}
	}
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			assert.ElementsMatch(t, documented[a.Meta.Context], slices.Collect(maps.Keys(a.Labels)), a.ChartID)
		}
	}
}
