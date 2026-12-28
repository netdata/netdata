// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_InstanceCharts(t *testing.T) {
	gateway := newFakeGateway(t)
	families := make(map[string]string) // by chart ID prefix
	for _, pool := range gateway.instances.StoragePools {
		families["storage_pool_"+pool.ID+"_"] = "pool " + pool.Name
	}
	for _, sdc := range gateway.instances.SDCs {
		families["sdc_"+sdc.ID+"_"] = "sdc " + sdc.IP
	}
	c := newTestCollector(t, gateway)

	plan := newPoller(t, c)()

	charted := make(map[string]bool)
	for _, action := range plan.Actions {
		chart, ok := action.(chartengine.CreateChartAction)
		if !ok || strings.HasPrefix(chart.ChartID, "system_") {
			continue
		}
		for prefix, family := range families {
			if strings.HasPrefix(chart.ChartID, prefix) {
				assert.Equal(t, family, chart.Meta.Family, chart.ChartID)
				charted[prefix] = true
			}
		}
	}
	assert.Len(t, charted, len(families))
}

// A discovery refreshes thresholds, spare capacity and connection state. It adds charts only for new instances.
func TestCollector_DiscoveryRefresh(t *testing.T) {
	gateway := newFakeGateway(t)
	pool, sdc := gateway.instances.StoragePools[0], gateway.instances.SDCs[0]
	stats := gateway.statistics.StoragePools[pool.ID]
	stats.MaxCapacityInKb, stats.CapacityInUseInKb = 200, 70
	gateway.statistics.StoragePools[pool.ID] = stats
	// The statistics include the instances before a discovery reports them.
	gateway.instances = client.Instances{}
	c := newTestCollector(t, gateway)
	poll := newPoller(t, c)
	plan := poll()
	systemCharts := c.ChartTemplateSet()
	assert.Empty(t, alertInputs(plan))
	assert.Empty(t, chartVariables(plan))

	pool.SparePercentage, pool.CapacityAlertHighThreshold, pool.CapacityAlertCriticalThreshold = 20, 75, 90
	sdc.MDMConnectionState = "Connected"
	gateway.instances.StoragePools = []client.StoragePool{pool}
	gateway.instances.SDCs = []client.SDC{sdc}
	plan = pollUntilDiscovery(c, poll)
	instanceCharts := c.ChartTemplateSet()
	assert.NotSame(t, systemCharts, instanceCharts)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	// 70 of (200 - 20%) is 43.75%, in hundredths.
	assert.Equal(t, map[string]int64{"used": 4375, "connected": 1}, alertInputs(plan))
	variablePrefix := "storage_pool_" + pool.ID + "_capacity_alert_"
	assert.Equal(t, map[string]float64{
		variablePrefix + "high_threshold":     75,
		variablePrefix + "critical_threshold": 90,
	}, chartVariables(plan))

	pool.SparePercentage, pool.CapacityAlertHighThreshold = 0, 80
	sdc.MDMConnectionState = "Disconnected"
	gateway.instances.StoragePools = []client.StoragePool{pool}
	gateway.instances.SDCs = []client.SDC{sdc}
	plan = pollUntilDiscovery(c, poll)
	assert.Same(t, instanceCharts, c.ChartTemplateSet())
	assert.Equal(t, map[string]int64{"used": 3500, "connected": 0}, alertInputs(plan))
	assert.Equal(t, map[string]float64{
		variablePrefix + "high_threshold":     80,
		variablePrefix + "critical_threshold": 90,
	}, chartVariables(plan))
}

// An instance without data keeps its charts. They show a gap instead of the last values.
func TestCollector_MissingInstances(t *testing.T) {
	tests := map[string]struct {
		drop func(*fakeGateway)
	}{
		"missing from the statistics": {
			drop: func(g *fakeGateway) { g.statistics.StoragePools, g.statistics.SDCs = nil, nil },
		},
		"missing from the discovery": {
			drop: func(g *fakeGateway) { g.instances = client.Instances{} },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			gateway := newFakeGateway(t)
			all := *gateway
			c := newTestCollector(t, gateway)
			poll := newPoller(t, c)
			charts := instanceUpdates(poll())
			require.NotEmpty(t, charts)

			test.drop(gateway)
			plan := pollUntilDiscovery(c, poll)
			updates := instanceUpdates(plan)
			assert.Len(t, updates, len(charts))
			for id, values := range updates {
				assert.Contains(t, charts, id)
				for _, v := range values {
					assert.True(t, v.IsEmpty, "%s/%s", id, v.Name)
				}
			}
			assert.Empty(t, chartVariables(plan))

			gateway.instances, gateway.statistics = all.instances, all.statistics
			for id, values := range instanceUpdates(pollUntilDiscovery(c, poll)) {
				for _, v := range values {
					assert.False(t, v.IsEmpty, "%s/%s", id, v.Name)
				}
			}
		})
	}
}

// An instance that is gone before a complete poll leaves no charts, which would stay empty until the job stops.
func TestCollector_NoChartsWithoutStatistics(t *testing.T) {
	gateway := newFakeGateway(t)
	instances := gateway.instances
	gateway.instances = client.Instances{}
	c := newTestCollector(t, gateway)
	poll := newPoller(t, c)
	poll()
	systemCharts := c.ChartTemplateSet()

	gateway.instances = instances
	gateway.failures[pathStatistics] = http.StatusBadGateway
	for range discoveryEvery {
		_, err := collecttest.CollectScalarSeries(c)
		require.ErrorContains(t, err, "502")
	}
	require.NotEmpty(t, c.inventory.pools)

	gateway.instances = client.Instances{}
	for range discoveryEvery {
		_, err := collecttest.CollectScalarSeries(c)
		require.ErrorContains(t, err, "502")
	}
	require.Empty(t, c.inventory.pools)

	delete(gateway.failures, pathStatistics)
	poll()
	assert.Same(t, systemCharts, c.ChartTemplateSet())
}

// newPoller returns a function that runs one collection cycle and plans its charts as the job does. The plans follow
// the changes of the template set.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	_, err = source.Capture()
	require.NoError(t, err)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()

	return func() chartengine.Plan {
		t.Helper()
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		set, err := source.Capture()
		require.NoError(t, err)
		require.NoError(t, cycle.CommitCycleSuccess())
		reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{
			TemplateSet: set,
		})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}

// pollUntilDiscovery returns the plan of the next poll that includes a discovery.
func pollUntilDiscovery(c *Collector, poll func() chartengine.Plan) chartengine.Plan {
	for {
		if plan := poll(); c.polls%discoveryEvery == 0 {
			return plan
		}
	}
}

func instanceUpdates(plan chartengine.Plan) map[string][]chartengine.UpdateDimensionValue {
	updates := make(map[string][]chartengine.UpdateDimensionValue)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok && !strings.HasPrefix(update.ChartID, "system_") {
			updates[update.ChartID] = update.Values
		}
	}
	return updates
}

func chartVariables(plan chartengine.Plan) map[string]float64 {
	vars := make(map[string]float64)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Variables {
				vars[v.Name] = v.Value
			}
		}
	}
	return vars
}

// alertInputs returns the values of the dimensions that the stock alerts read.
func alertInputs(plan chartengine.Plan) map[string]int64 {
	inputs := make(map[string]int64)
	for _, values := range instanceUpdates(plan) {
		for _, v := range values {
			if !v.IsEmpty && (v.Name == "used" || v.Name == "connected") {
				inputs[v.Name] = v.Int64
			}
		}
	}
	return inputs
}
