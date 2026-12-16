// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"errors"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A UDP port keeps its charts, with gaps, for as long as its checks have no result.
func TestCollector_UDPChartsHaveGaps(t *testing.T) {
	network := &fakeNetwork{}
	c := newTestCollector(network, []int{80}, []int{53})
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	// The port answers during detection only, so even its first collection has no result.
	network.udpErr = errors.New("unavailable")
	plan := collectPlan(t, c, engine)
	udpCharts := createdCharts(plan, "53")
	require.NotEmpty(t, udpCharts)
	assert.Equal(t, udpCharts, gapCharts(plan))

	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan = collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, udpCharts, gapCharts(plan))
	}

	network.udpErr = nil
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

func createdCharts(plan chartengine.Plan, port string) map[string]bool {
	charts := make(map[string]bool)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok && create.Labels["port"] == port {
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
