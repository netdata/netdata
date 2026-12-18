// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestCollector_ChartLabelsMatchMetadata(t *testing.T) {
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
	documented := make(map[string][]string) // context -> label names
	for _, scope := range metadata.Modules[0].Metrics.Scopes {
		var labels []string
		for _, label := range scope.Labels {
			labels = append(labels, label.Name)
		}
		for _, metric := range scope.Metrics {
			documented[metric.Name] = labels
		}
	}

	c := New()
	c.varnishstat = &mockVarnishstat{
		output: dataVarnish71,
	}
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	created := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			created[a.Meta.Context] = true
			assert.ElementsMatch(t, documented[a.Meta.Context], slices.Collect(maps.Keys(a.Labels)), a.ChartID)
		}
	}
	for context := range documented {
		assert.True(t, created[context], "no chart for the documented context %s", context)
	}
}

// Backend and storage charts go after one successful report without their instance, and come back with it. A failed
// report removes nothing.
func TestCollector_ChartLifecycle(t *testing.T) {
	// The names of the instances that stay share a prefix with the names of those that go.
	const staying = "VBE.boot.api_v2.bereq_hdrbytes 3 . Request header bytes\nSMA.s0_v2.g_space 4 . Bytes available\n"
	const all = staying + "VBE.boot.api.bereq_hdrbytes 15 . Request header bytes\nSMA.s0.g_space 21 . Bytes available\n"

	varnishstat := &mockVarnishstat{
		output: []byte(all),
	}
	c := New()
	c.varnishstat = varnishstat
	engine := collecttest.NewChartEngine(t, c)

	first := summarizePlan(collecttest.CollectPlan(t, c, engine))
	going := first.instanceCharts("boot.api", "SMA.s0")
	stayingCharts := first.instanceCharts("boot.api_v2", "SMA.s0_v2")
	require.Len(t, going, 3)
	require.Len(t, stayingCharts, 3)

	varnishstat.err = errVarnishstat
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, errVarnishstat)
	varnishstat.err = nil
	afterFailure := summarizePlan(collecttest.CollectPlan(t, c, engine))
	assert.Empty(t, afterFailure.created)
	assert.Empty(t, afterFailure.removed)

	// Stay away longer than the metric store keeps series (ten successful cycles).
	varnishstat.output = []byte(staying)
	for i := range 12 {
		plan := summarizePlan(collecttest.CollectPlan(t, c, engine))
		if i == 0 {
			assert.ElementsMatch(t, going, plan.removed)
		} else {
			assert.Empty(t, plan.removed)
		}
		assert.Empty(t, plan.created)
		assert.Subset(t, plan.updated, stayingCharts)
	}

	varnishstat.output = []byte(all)
	back := summarizePlan(collecttest.CollectPlan(t, c, engine))
	assert.ElementsMatch(t, going, slices.Collect(maps.Keys(back.created)))
}

type planSummary struct {
	created map[string]string // chart ID -> value of the backend or storage label
	updated []string
	removed []string
}

func summarizePlan(plan chartengine.Plan) planSummary {
	summary := planSummary{
		created: make(map[string]string),
	}
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			summary.created[a.ChartID] = a.Labels["backend"] + a.Labels["storage"]
		case chartengine.UpdateChartAction:
			summary.updated = append(summary.updated, a.ChartID)
		case chartengine.RemoveChartAction:
			summary.removed = append(summary.removed, a.ChartID)
		}
	}
	return summary
}

func (s planSummary) instanceCharts(instances ...string) []string {
	var ids []string
	for id, instance := range s.created {
		if slices.Contains(instances, instance) {
			ids = append(ids, id)
		}
	}
	return ids
}
