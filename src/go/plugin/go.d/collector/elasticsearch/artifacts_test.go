// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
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
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/elasticsearch.conf")
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_tasks" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"nodes":{}}`))
	}))
	t.Cleanup(srv.Close)
	creator := collectorapi.DefaultRegistry["elasticsearch"]
	c := creator.CreateV2().(*Collector)
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	charts, err := collecttest.ChartTemplateCharts(template)
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	for _, id := range []string{"collector-go.d.plugin-elasticsearch", "collector-go.d.plugin-opensearch"} {
		t.Run(id, func(t *testing.T) {
			module, err := collecttest.DecodeMetadataModule(metadata, id)
			require.NoError(t, err)
			require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
			collecttest.AssertHealthAlertsMatchMetadataWith(t, health, metadata, collecttest.HealthAlertsCheck{
				ModuleID:      id,
				ChartTemplate: template,
			})
			collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
				ModuleID:      id,
				Module:        "elasticsearch",
				Methods:       creator.SharedFunctions(),
				Handler:       c.funcRouter,
				JobSelectable: true,
			})
		})
	}
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["elasticsearch"], New().Config)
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
	raw, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	c := New()
	c.CollectIndicesStats = true
	testServer(t, c, serveStats)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	for _, module := range doc.Modules {
		labels := make(map[string][]string)
		for _, scope := range module.Metrics.Scopes {
			for _, metric := range scope.Metrics {
				for _, l := range scope.Labels {
					labels[metric.Name] = append(labels[metric.Name], l.Name)
				}
			}
		}
		for _, a := range plan.Actions {
			if ch, ok := a.(chartengine.CreateChartAction); ok {
				assert.ElementsMatch(t, labels[ch.Meta.Context], slices.Collect(maps.Keys(ch.Labels)), ch.ChartID)
			}
		}
	}
}
