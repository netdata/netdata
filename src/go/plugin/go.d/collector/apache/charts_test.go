// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first valid report decides which charts a job has.
func TestCollector_OptionalCharts(t *testing.T) {
	const minimalStatus = "BusyWorkers: 0\nIdleWorkers: 1\nScoreboard: _\n"
	minimalCharts := []string{"scoreboard", "workers"}

	tests := map[string]struct {
		status string
		want   []string
	}{
		"none": {
			status: minimalStatus,
			want:   minimalCharts,
		},
		"asynchronous MPM": {
			status: minimalStatus + "ConnsTotal: 0\nConnsAsyncKeepAlive: 0\n",
			want:   append([]string{"connections", "conns_async"}, minimalCharts...),
		},
		"extended status": {
			status: minimalStatus + "Total Accesses: 0\n",
			want:   append([]string{"requests", "net", "reqpersec", "bytespersec", "bytesperreq", "uptime"}, minimalCharts...),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, setStatus := newTestCollector(t, []byte(test.status))
			require.NoError(t, c.Check(t.Context()))

			setStatus(dataEventExtendedStatus)

			var charts []string
			for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
				if chart, ok := action.(chartengine.CreateChartAction); ok {
					charts = append(charts, chart.ChartID)
					assert.Empty(t, chart.Labels, chart.ChartID)
				}
			}
			assert.ElementsMatch(t, test.want, charts)
		})
	}
}

// The charts and their dimensions stay, with gaps, while the server does not report a value.
func TestCollector_ChartsHaveGaps(t *testing.T) {
	c, setStatus := newTestCollector(t, dataEventExtendedStatus)
	require.NoError(t, c.Check(t.Context()))
	engine := newTestEngine(t, c)

	// The values disappear right after the detection, so even the first collection has gaps.
	setStatus([]byte("BusyWorkers: 0\nIdleWorkers: unknown\n"))
	plan := collectPlan(t, c, engine)
	dimensions := dimensionsWithValue(plan)
	require.NotEmpty(t, dimensions)
	for dimension, hasValue := range dimensions {
		assert.Equal(t, dimension == "workers/busy", hasValue, dimension)
	}

	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan = collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, dimensions, dimensionsWithValue(plan))
	}

	setStatus(dataEventExtendedStatus)
	plan = collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	recovered := dimensionsWithValue(plan)
	assert.Len(t, recovered, len(dimensions))
	for dimension, hasValue := range recovered {
		assert.True(t, hasValue, dimension)
	}
}

func newTestEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

// dimensionsWithValue tells for every updated dimension whether it has a value or a gap.
func dimensionsWithValue(plan chartengine.Plan) map[string]bool {
	dimensions := make(map[string]bool)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				dimensions[update.ChartID+"/"+value.Name] = !value.IsEmpty
			}
		}
	}
	return dimensions
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		switch action.(type) {
		case chartengine.UpdateChartAction:
		default:
			assert.Failf(t, "charts changed", "%T: %+v", action, action)
		}
	}
}
