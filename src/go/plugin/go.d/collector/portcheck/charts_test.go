// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Charts stay, with gaps, for as long as a check has nothing to show: UDP charts without a result, and TCP connection
// latency without a connection.
func TestCollector_ChartsHaveGaps(t *testing.T) {
	network := &fakeNetwork{}
	c := newTestCollector(network, []int{80}, []int{53})
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	// The ports answer during detection only, so even the first collection has gaps.
	network.tcpErr, network.udpErr = errRefused, errUnavailable
	plan := collectPlan(t, c, engine)
	want := createdCharts(plan, func(chart chartengine.CreateChartAction) bool {
		return chart.Labels["port"] == "53" || chart.Meta.Context == "portcheck.latency"
	})
	require.Len(t, want, 3)
	assert.Equal(t, want, gapCharts(plan))

	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan = collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, want, gapCharts(plan))
	}

	network.tcpErr, network.udpErr = nil, nil
	plan = collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	assert.Empty(t, gapCharts(plan))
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

func createdCharts(plan chartengine.Plan, match func(chartengine.CreateChartAction) bool) map[string]bool {
	charts := make(map[string]bool)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok && match(create) {
			charts[create.ChartID] = true
		}
	}
	return charts
}

// gapCharts returns the updated charts without a single value.
func gapCharts(plan chartengine.Plan) map[string]bool {
	charts := make(map[string]bool)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		empty := true
		for _, value := range update.Values {
			empty = empty && value.IsEmpty
		}
		if empty {
			charts[update.ChartID] = true
		}
	}
	return charts
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			assert.Fail(t, "chart created", action.ChartID)
		case chartengine.RemoveChartAction:
			assert.Fail(t, "chart removed", action.ChartID)
		}
	}
}
