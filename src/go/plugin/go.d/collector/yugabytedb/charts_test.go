// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func TestCollector_ServiceCharts(t *testing.T) {
	type chart struct {
		context, title, family string
	}
	tests := map[string]struct {
		metricID, metric string
		want             map[string]chart
	}{
		"service of a master": {
			metricID: "yb.master",
			metric:   "handler_latency_yb_tserver_PgClientService_Perform_count",
			want: map[string]chart{
				"master_pgclientservice_operations_Perform": {
					context: "yugabytedb.master_pgclientservice_operations",
					title:   "Master PgClientService Operations",
					family:  "master svc operations",
				},
			},
		},
		"service of a tablet server": {
			metricID: "yb.tabletserver",
			metric:   "handler_latency_yb_tserver_PgClientService_Perform_sum",
			want: map[string]chart{
				"tserver_pgclientservice_latency_Perform": {
					context: "yugabytedb.tserver_pgclientservice_operations_latency",
					title:   "TServer PgClientService Operation Latency",
					family:  "tserver svc operations",
				},
			},
		},
		"consensus service": {
			metricID: "yb.tabletserver",
			metric:   "service_request_bytes_yb_consensus_ConsensusService_UpdateConsensus",
			want: map[string]chart{
				"tserver_consensus_traffic_UpdateConsensus": {
					context: "yugabytedb.tserver_consensus_traffic",
					title:   "TServer Consensus Traffic",
					family:  "tserver consensus operations",
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, metricLine(test.metricID, test.metric, 1))

			charts := make(map[string]chart)
			for id, meta := range createdCharts(newPoller(t, c)()) {
				charts[id] = chart{
					context: meta.Context,
					title:   meta.Title,
					family:  meta.Family,
				}
			}

			assert.Equal(t, test.want, charts)
		})
	}
}

// Two services can have an operation with the same name.
func TestCollector_NewServiceGetsItsOwnCharts(t *testing.T) {
	const (
		first  = "handler_latency_yb_tserver_TabletServerService_Read_count"
		second = "handler_latency_yb_tserver_PgClientService_Read_count"
	)
	c, server := newTestCollector(t, metricLine("yb.tabletserver", first, 1))
	poll := newPoller(t, c)
	require.Contains(t, createdCharts(poll()), "tserver_tabletserverservice_operations_Read")
	charts := c.ChartTemplateSet()

	require.Empty(t, createdCharts(poll()))
	assert.Same(t, charts, c.ChartTemplateSet())

	server.metrics += metricLine("yb.tabletserver", second, 2)
	created := createdCharts(poll())

	assert.Len(t, created, 1)
	assert.Contains(t, created, "tserver_pgclientservice_operations_Read")
}

// Netdata turns a total into a rate only with the incremental algorithm.
func TestCollector_RateUnitsHaveRates(t *testing.T) {
	for _, server := range []string{"master", "tserver", "ycql", "ysql"} {
		t.Run(server, func(t *testing.T) {
			c, _ := newTestCollector(t, string(readFile(t, "testdata/v2.23.1/"+server+"-metrics.txt")))

			rates := 0
			for _, action := range newPoller(t, c)().Actions {
				dim, ok := action.(chartengine.CreateDimensionAction)
				if !ok || !strings.HasSuffix(dim.ChartMeta.Units, "/s") {
					continue
				}
				rates++
				assert.EqualValues(t, "incremental", dim.Algorithm, "%s of %s", dim.Name, dim.ChartID)
			}
			assert.NotZero(t, rates)
		})
	}
}

func createdCharts(plan chartengine.Plan) map[string]chartengine.ChartMeta {
	charts := make(map[string]chartengine.ChartMeta)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			charts[create.ChartID] = create.Meta
		}
	}
	return charts
}

// newPoller plans the charts of consecutive collections as the job does, with the templates each of them leaves.
func newPoller(t *testing.T, c *Collector) func() chartengine.Plan {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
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
