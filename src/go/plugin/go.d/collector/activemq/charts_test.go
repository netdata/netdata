// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ChartTemplate(t *testing.T) {
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	c, _ := newTestCollector(t, reports("orders", "orders"))
	require.NoError(t, c.Init(t.Context()))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, data, c.ChartTemplateYAML(), nil)

	var doc struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	require.Len(t, doc.Modules, 1)
	require.Len(t, doc.Modules[0].Metrics.Scopes, 1)
	var keys []string
	for _, label := range doc.Modules[0].Metrics.Scopes[0].Labels {
		keys = append(keys, label.Name)
	}
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			assert.ElementsMatch(t, keys, slices.Collect(maps.Keys(create.Labels)))
		}
	}
}

func TestCollector_ChartLifecycle(t *testing.T) {
	c, set := newTestCollector(t, reports("orders", "orders"))
	require.NoError(t, c.Init(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan {
		t.Helper()
		return collecttest.CollectPlan(t, c, engine)
	}
	created := func(plan chartengine.Plan) []string {
		var ids []string
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.CreateChartAction); ok {
				ids = append(ids, a.ChartID)
			}
		}
		return ids
	}
	removed := func(plan chartengine.Plan) []string {
		var ids []string
		for _, action := range plan.Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				ids = append(ids, a.ChartID)
			}
		}
		return ids
	}

	first := created(poll())
	require.NotEmpty(t, first)
	set(reports("orders extra", "orders new"))
	added := created(poll())
	require.NotEmpty(t, added)

	set(inventory{queues: "<queues/>"})
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)

	set(reports("orders", "orders"))
	assert.ElementsMatch(t, added, removed(poll()))
	set(reports("", ""))
	assert.ElementsMatch(t, first, removed(poll()))
	for range 12 {
		assert.Empty(t, poll().Actions)
	}
	set(reports("orders", "orders"))
	assert.ElementsMatch(t, first, created(poll()))
}

func TestCollector_DestinationIdentity(t *testing.T) {
	prefix := strings.Repeat("a", 810)
	names := []string{"orders.eu", "orders_eu", "orders:5Feu", "orders'eu", "orderseu", prefix + "a", prefix + "b"}
	c, _ := newTestCollector(t, reports(strings.Join(names, " "), "orders.eu"))
	require.NoError(t, c.Init(t.Context()))
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	wire, err := chartemit.InspectPlan(plan, chartemit.EmitEnv{TypeID: "activemq_test"})
	require.NoError(t, err)
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	for ctx := range charts {
		ids := make(map[string]bool)
		for _, chart := range wire.Charts {
			if chart.SourceContext == ctx {
				ids[chart.WireChartID] = true
			}
		}
		assert.Len(t, ids, len(names)+1, ctx)
	}
}
