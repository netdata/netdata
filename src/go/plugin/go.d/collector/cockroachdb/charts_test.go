// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// The collector scales values and the template scales them back, so check what a chart shows.
func TestCollector_ChartsShowScaledValues(t *testing.T) {
	c, _ := newTestCollector(t, marker+`
sys_cpu_user_percent 0.29
rebalancing_queriespersecond 1.5
rocksdb_block_cache_hits 1
rocksdb_block_cache_misses 2
sys_host_net_recv_bytes 1250
sys_host_net_send_bytes 500
`)

	got := shownValues(collectPlan(t, c, newTestEngine(t, c)))

	want := map[string]float64{
		"cockroachdb_process_cpu_time_percentage.user": 29,
		"cockroachdb_rebalancing_queries.avg":          1.5,
		"cockroachdb_rocksdb_cache_hit_rate.hit rate":  33.333,
		"cockroachdb_rocksdb_cache_operations.hits":    1,
		"cockroachdb_rocksdb_cache_operations.misses":  2,
		"cockroachdb_host_network_bandwidth.received":  10, // kilobits
		"cockroachdb_host_network_bandwidth.sent":      -4,
	}
	require.Len(t, got, len(want))
	assert.InDeltaMapValues(t, want, got, 1e-9)
}

// CockroachDB counts statements from the start of the node. Every chart of them shows a rate, whatever the statement.
func TestCollector_StatementChartsShowRates(t *testing.T) {
	c, _ := newTestCollector(t, string(readFile(t, "testdata/metrics.txt")))

	algorithms := make(map[string]chartengine.Algorithm)
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		action, ok := action.(chartengine.CreateDimensionAction)
		if ok && strings.HasSuffix(action.ChartMeta.Context, "_statements") {
			algorithms[action.ChartMeta.Context+"."+action.Name] = action.Algorithm
		}
	}

	require.NotEmpty(t, algorithms)
	for dimension, algorithm := range algorithms {
		assert.Equal(t, chartengine.AlgorithmIncremental, algorithm, dimension)
	}
}

// Versions differ in the metrics they report, and a scrape can have none of a chart's metrics.
func TestCollector_ChartsHaveGaps(t *testing.T) {
	const partial = marker + "sys_uptime 1\n"
	const full = partial + "sys_fd_open 3\nreplicas 4\nreplicas_quiescent 1\n"

	c, node := newTestCollector(t, full)
	engine := newTestEngine(t, c)
	want := map[string][]string{
		"cockroachdb_process_uptime":           {"uptime"},
		"cockroachdb_process_file_descriptors": {"open"},
		"cockroachdb_replicas":                 {"replicas"},
		"cockroachdb_replicas_quiescence":      {"quiescent", "active"},
	}
	assert.Equal(t, want, collectedDimensions(collectPlan(t, c, engine)))

	node.metrics = partial
	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 25 {
		plan := collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, map[string][]string{
			"cockroachdb_process_uptime": {"uptime"},
		}, collectedDimensions(plan))
	}

	node.metrics = full
	plan := collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	assert.Equal(t, want, collectedDimensions(plan))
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

// shownValues returns what the dimensions created in a plan show, as "chart.dimension".
func shownValues(plan chartengine.Plan) map[string]float64 {
	scales := make(map[string]float64)
	values := make(map[string]float64)
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.CreateDimensionAction:
			scales[action.ChartID+"."+action.Name] = float64(action.Multiplier) / float64(action.Divisor)
		case chartengine.UpdateChartAction:
			for _, value := range action.Values {
				if !value.IsEmpty {
					values[action.ChartID+"."+value.Name] = float64(value.Int64)
				}
			}
		}
	}
	for id := range values {
		values[id] *= scales[id]
	}
	return values
}

// collectedDimensions returns the dimensions with a value, by chart.
func collectedDimensions(plan chartengine.Plan) map[string][]string {
	dimensions := make(map[string][]string)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		for _, value := range update.Values {
			if !value.IsEmpty {
				dimensions[update.ChartID] = append(dimensions[update.ChartID], value.Name)
			}
		}
	}
	return dimensions
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		_, ok := action.(chartengine.UpdateChartAction)
		assert.Truef(t, ok, "unexpected %T", action)
	}
}
