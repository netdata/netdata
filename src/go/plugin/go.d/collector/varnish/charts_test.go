// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestArtifacts(t *testing.T) {
	c := New()
	metadata := readFile(t, "metadata.yaml")
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)

	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml", collecttest.ConfigSchemaCheck{
		Defaults: true,
	})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	creator, ok := collectorapi.DefaultRegistry.Lookup("varnish")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	var schema struct {
		JSONSchema struct {
			Properties map[string]struct{ Default any }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(creator.JobConfigSchema), &schema))
	defaults := make(map[string]any)
	for name, prop := range schema.JSONSchema.Properties {
		if prop.Default != nil {
			defaults[name] = prop.Default
		}
	}
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	// The job runtime supplies update_every before the collector decodes the configuration.
	want := creator.CreateV2().Configuration().(Config)
	want.UpdateEvery = creator.Defaults.UpdateEvery
	assert.Equal(t, want, fromSchema)
}

func TestCollector_ChartLabelsAndValues(t *testing.T) {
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
	want := make(map[string][]string)
	for _, scope := range doc.Modules[0].Metrics.Scopes {
		var keys []string
		for _, label := range scope.Labels {
			keys = append(keys, label.Name)
		}
		for _, metric := range scope.Metrics {
			want[metric.Name] = keys
		}
	}

	// Check the labels the planner actually promotes, including one-dimension charts.
	c := New()
	c.exec = &mockVarnishstat{
		data: readFile(t, "testdata/v7.1/varnishstat.txt"),
	}
	plan := collectPlan(t, c, newChartEngine(t, c))
	seen := make(map[string]bool)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			seen[a.Meta.Context] = true
			assert.ElementsMatch(t, want[a.Meta.Context], slices.Collect(maps.Keys(a.Labels)), a.ChartID)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				assert.False(t, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
			}
		}
	}
	for ctx := range want {
		assert.True(t, seen[ctx], ctx)
	}
}

func TestCollector_ChartLifecycle(t *testing.T) {
	const survivor = `VBE.boot.api_test.bereq_hdrbytes 0 . Request header bytes
SMA.s0_test.g_space 0 . Bytes available
`
	const full = survivor + `VBE.boot.api.bereq_hdrbytes 15 . Request header bytes
SMA.s0.g_space 21 . Bytes available
MAIN.client_req 7 . Good client requests received
`
	exec := &mockVarnishstat{
		data: []byte(full),
	}
	c := New()
	c.exec = exec
	require.NoError(t, c.Check(t.Context()))
	engine := newChartEngine(t, c)

	// A successful poll supersedes detection. Measurements from Check must not leak into it.
	exec.data = []byte(survivor)
	first := collectPlan(t, c, engine)
	var kept []string
	for _, action := range first.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if name, ok := a.Labels["backend"]; ok {
				assert.Equal(t, "boot.api_test", name)
			}
			if name, ok := a.Labels["storage"]; ok {
				assert.Equal(t, "SMA.s0_test", name)
			}
			kept = append(kept, a.ChartID)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					assert.Zero(t, v.Int64)
				}
			}
		}
	}
	require.NotEmpty(t, kept)

	exec.data = []byte(full)
	added := createdChartIDs(collectPlan(t, c, engine))
	require.NotEmpty(t, added)

	// A failed poll does not expire anything. A successful one retires only the missing instances,
	// even when their names are prefixes of names still in the report.
	exec.data = nil
	require.Error(t, collectCycle(t, c, t.Context()))
	exec.data = []byte(full)
	for _, action := range collectPlan(t, c, engine).Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, action)
	}

	exec.data = []byte(survivor)
	// Stay absent beyond the store's default ten successful cycles of retention.
	for i := range 12 {
		var removed, updated []string
		var measured []int64
		for _, action := range collectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.RemoveChartAction:
				removed = append(removed, a.ChartID)
			case chartengine.UpdateChartAction:
				updated = append(updated, a.ChartID)
				for _, v := range a.Values {
					if !v.IsEmpty {
						measured = append(measured, v.Int64)
					}
				}
			}
		}
		if i == 0 {
			assert.ElementsMatch(t, added, removed)
		} else {
			assert.Empty(t, removed)
		}
		assert.ElementsMatch(t, kept, updated)
		assert.Equal(t, []int64{0, 0}, measured)
	}

	exec.data = []byte(full)
	assert.ElementsMatch(t, added, createdChartIDs(collectPlan(t, c, engine)))
}

func createdChartIDs(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

func newChartEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t, c, t.Context()))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
