// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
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
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["bind"], New().Config)
}

// The labels of every chart the fixtures create are the labels its metadata scope documents.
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
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(data, &metadata))
	require.Len(t, metadata.Modules, 1)

	documented := make(map[string][]string)
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		var keys []string
		for _, label := range scope.Labels {
			keys = append(keys, label.Name)
		}
		slices.Sort(keys)
		for _, metric := range scope.Metrics {
			documented[metric.Name] = keys
		}
	}

	created := make(map[string][]string)
	for _, file := range []string{"query-server.json", "authoritative.json"} {
		c := newTestCollector(t, "/json/v1", respond(fixture(t, file)))
		plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok {
				labels := slices.Sorted(maps.Keys(a.Labels))
				assert.Equal(t, documented[a.Meta.Context], labels, a.ChartID)
				created[a.Meta.Context] = labels
			}
		}
	}
	assert.Equal(t, documented, created)
}
