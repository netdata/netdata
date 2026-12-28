// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["nginxplus"], New().Config)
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

	documented := make(map[string][]string)
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		var labels []string
		for _, label := range scope.Labels {
			labels = append(labels, label.Name)
		}
		slices.Sort(labels)
		for _, metric := range scope.Metrics {
			documented[metric.Name] = labels
		}
	}

	c, _ := newTestCollector(t)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	emitted := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			emitted[a.Meta.Context] = slices.Sorted(maps.Keys(a.Labels))
		}
	}
	assert.Equal(t, documented, emitted)
}
