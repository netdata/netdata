// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// The replies are from real servers.
func TestCollector_ChartCoverage(t *testing.T) {
	for name, tc := range map[string]struct {
		cumulative bool
		replies    []string
	}{
		"extended statistics": {
			replies: []string{"extended.txt"},
		},
		"polls reset the counters": {
			replies: []string{
				"lifecycle/reset/extended1.txt",
				"lifecycle/reset/extended2.txt",
				"lifecycle/reset/extended3.txt",
			},
		},
		"cumulative counters": {
			cumulative: true,
			replies: []string{
				"lifecycle/cumulative/extended1.txt",
				"lifecycle/cumulative/extended2.txt",
				"lifecycle/cumulative/extended3.txt",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeUnbound(t, "")
			c := newTestCollector(t, server, tc.cumulative)
			for _, reply := range tc.replies {
				server.setReply(string(readFile(t, "testdata/stats/"+reply)))
				_, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
		})
	}
}

func TestChartTemplateHasEachStatistic(t *testing.T) {
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	require.NoError(t, err)
	charted := make([][]string, len(spec.Groups)) // the selectors of each group
	for i, group := range spec.Groups {
		for _, chart := range group.Charts {
			for _, dim := range chart.Dimensions {
				charted[i] = append(charted[i], dim.Selector)
			}
		}
	}

	var totals []string
	for _, name := range threadStatNames {
		totals = append(totals, "total."+name)
	}
	require.Len(t, charted, 2)
	assert.ElementsMatch(t, append(totals, "total.num.cachehits", "total.num.cachemiss"), charted[0],
		"cache hits and misses have two charts")
	assert.ElementsMatch(t, slices.Concat(serverStatNames, dnsStatNames), charted[1])
}

// Counters that each poll resets are counts of the poll. Cumulative counters need rates.
func TestCollector_ChartAlgorithms(t *testing.T) {
	type chart struct {
		units     string
		algorithm string
	}
	for name, tc := range map[string]struct {
		cumulative bool
		want       map[string]chart
	}{
		"polls reset the counters": {
			want: map[string]chart{
				"queries":                  {units: "queries", algorithm: "absolute"},
				"cache_percentage":         {units: "percentage", algorithm: "percentage-of-absolute-row"},
				"thread1_queries":          {units: "queries", algorithm: "absolute"},
				"thread1_cache_percentage": {units: "percentage", algorithm: "percentage-of-absolute-row"},
			},
		},
		"cumulative counters": {
			cumulative: true,
			want: map[string]chart{
				"queries":                  {units: "queries/s", algorithm: "incremental"},
				"cache_percentage":         {units: "percentage", algorithm: "percentage-of-incremental-row"},
				"thread1_queries":          {units: "queries/s", algorithm: "incremental"},
				"thread1_cache_percentage": {units: "percentage", algorithm: "percentage-of-incremental-row"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeUnbound(t, string(readFile(t, "testdata/stats/common.txt")))
			c := newTestCollector(t, server, tc.cumulative)
			got := make(map[string]chart)
			for _, created := range createdCharts(newPoller(t, c)()) {
				if _, ok := tc.want[created.ChartID]; ok {
					got[created.ChartID] = chart{
						units:     created.Meta.Units,
						algorithm: string(created.Meta.Algorithm),
					}
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The statistics mode of unbound.conf applies to the command and to the charts.
func TestCollector_CumulativeUnboundConf(t *testing.T) {
	server := newFakeUnbound(t, "total.num.queries=7\n")
	c := New()
	c.Address = server.listener.Addr().String()
	c.ConfPath = writeUnboundConf(t, "statistics-cumulative: yes\ncontrol-use-cert: no")
	c.Timeout = confopt.Duration(30 * time.Second) // for slow machines
	require.NoError(t, c.Init(t.Context()))

	charts := createdCharts(newPoller(t, c)())
	require.Len(t, charts, 1)
	assert.Equal(t, "queries/s", charts[0].Meta.Units)
	assert.Equal(t, []string{"UBCT1 stats_noreset"}, server.received())
}

// Unbound can restart without extended statistics.
func TestCollector_ChartsStay(t *testing.T) {
	server := newFakeUnbound(t, string(readFile(t, "testdata/stats/extended.txt")))
	c := newTestCollector(t, server, false)
	poll := newPoller(t, c)
	require.NotEmpty(t, createdCharts(poll()))

	server.setReply("total.num.queries=7\n")
	for range 25 {
		for _, action := range poll().Actions {
			require.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}
}

func TestCollector_ThreadCharts(t *testing.T) {
	const (
		oneThread  = "thread0.num.queries=7\ntotal.num.queries=7\n"
		twoThreads = "thread0.num.queries=28\nthread1.num.queries=16\ntotal.num.queries=44\n"
	)
	server := newFakeUnbound(t, oneThread)
	c := newTestCollector(t, server, false)
	poll := newPoller(t, c)
	assert.Equal(t, map[string]int64{"queries": 7}, updatedCharts(poll()))

	server.setReply(twoThreads)
	plan := poll()
	assert.Equal(t, map[string]int64{"queries": 44, "thread0_queries": 28, "thread1_queries": 16}, updatedCharts(plan))
	type meta struct {
		title    string
		family   string
		priority int
	}
	created := make(map[string]meta) // by chart ID
	for _, chart := range createdCharts(plan) {
		created[chart.ChartID] = meta{
			title:    chart.Meta.Title,
			family:   chart.Meta.Family,
			priority: chart.Meta.Priority,
		}
	}
	assert.Equal(t, map[string]meta{
		"thread0_queries": {title: "Thread0 Received Queries", family: "thread0_stats", priority: 70024},
		"thread1_queries": {title: "Thread1 Received Queries", family: "thread1_stats", priority: 70024},
	}, created)
	templates := c.ChartTemplateSet()

	// After a restart of Unbound with one thread, both threads keep their charts, for longer than the store keeps the
	// last values.
	server.setReply(oneThread)
	for range 25 {
		plan := poll()
		assert.Equal(t, map[string]int64{"queries": 7, "thread0_queries": 7}, updatedCharts(plan))
		for _, action := range plan.Actions {
			require.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}

	server.setReply(twoThreads)
	plan = poll()
	assert.Equal(t, map[string]int64{"queries": 44, "thread0_queries": 28, "thread1_queries": 16}, updatedCharts(plan))
	assert.Empty(t, createdCharts(plan))
	assert.Same(t, templates, c.ChartTemplateSet())
}

func createdCharts(plan chartengine.Plan) []chartengine.CreateChartAction {
	var charts []chartengine.CreateChartAction
	for _, action := range plan.Actions {
		if chart, ok := action.(chartengine.CreateChartAction); ok {
			charts = append(charts, chart)
		}
	}
	return charts
}

// updatedCharts returns the sum of the dimension values of each chart that has values.
func updatedCharts(plan chartengine.Plan) map[string]int64 {
	sums := make(map[string]int64)
	for _, action := range plan.Actions {
		chart, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		for _, value := range chart.Values {
			if !value.IsEmpty {
				sums[chart.ChartID] += value.Int64
			}
		}
	}
	return sums
}

// newPoller returns a function that runs one collection cycle and plans its charts as the job does. The plans follow
// the charts across polls.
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
