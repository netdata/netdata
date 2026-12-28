// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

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
	for _, action := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			context := create.Meta.Context
			assert.Equal(t, documented[context], slices.Sorted(maps.Keys(create.Labels)), context)
		}
	}
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	want := New().Config
	want.LoopMode = true // The form shows one default for all platforms. Windows ignores the option.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["nvidia_smi"], want)
}
