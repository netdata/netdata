// SPDX-License-Identifier: GPL-3.0-or-later

package nats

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
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(
		t,
		readFile(t, "metadata.yaml"),
		chartTemplateYAML,
		map[string][]string{
			"health_status": {"ok", "error"},
		},
	)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["nats"], New().Config)
}

func TestChartLabelsMatchMetadata(t *testing.T) {
	var doc struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels  []struct{ Name string }
					Metrics []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(readFile(t, "metadata.yaml"), &doc))
	require.Len(t, doc.Modules, 1)

	documented := make(map[string][]string)
	for _, scope := range doc.Modules[0].Metrics.Scopes {
		for _, metric := range scope.Metrics {
			for _, label := range scope.Labels {
				documented[metric.Name] = append(documented[metric.Name], label.Name)
			}
		}
	}

	c := testCollector(t, nil)
	created := make(map[string]bool)
	for _, a := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok {
			created[ch.Meta.Context] = true
			assert.ElementsMatch(t, documented[ch.Meta.Context], slices.Collect(maps.Keys(ch.Labels)), ch.ChartID)
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(documented)), slices.Collect(maps.Keys(created)))
}
