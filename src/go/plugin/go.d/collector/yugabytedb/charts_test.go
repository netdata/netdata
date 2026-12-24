// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// Run the same planner across scrapes, including changes to the native template set.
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

// Review native template changes with
// go test ./plugin/go.d/collector/yugabytedb -run ChartSnapshot -update-chart-snapshot
var updateChartSnapshot = flag.Bool("update-chart-snapshot", false, "rewrite the YugabyteDB chart snapshot")

func TestCollector_ChartSnapshot(t *testing.T) {
	charts := make(map[string]charttpl.Chart)
	var rows []string
	for _, role := range []string{"master", "tserver", "ycql", "ysql"} {
		c, _ := newTestCollector(t, string(readFixture(t, "v2.23.1/"+role+"-metrics.txt")))
		require.NoError(t, c.Check(t.Context()))
		detected := c.ChartTemplateSet()
		plan := newPoller(t, c)()
		assert.Same(t, detected, c.ChartTemplateSet())
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		for _, entry := range c.ChartTemplateSet().Entries() {
			for _, group := range entry.Groups {
				for _, ch := range group.Charts {
					charts[entry.ContextNamespace+"."+ch.Context] = ch
				}
			}
		}
		rows = append(rows, snapshotRows(t, role, plan)...)
	}
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	metadata, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(metadata.Metrics, charts, nil))
	slices.Sort(rows)
	const file = "testdata/chart-snapshot.tsv"
	const header = "server\tchart\tcontext\tlabels\tfamily\ttitle\ttype\tunits\tpriority\t" +
		"order\tdimension\talgorithm\tmultiplier\tdivisor\thidden\tfloat\tvalue\n"
	got := header + strings.Join(rows, "\n") + "\n"
	if *updateChartSnapshot {
		require.NoError(t, os.WriteFile(file, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}

func snapshotRows(t *testing.T, role string, plan chartengine.Plan) []string {
	t.Helper()
	var rows []string
	labels := make(map[string]map[string]string)
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			labels[a.ChartID] = a.Labels
		case chartengine.CreateDimensionAction:
			dims[[2]string{a.ChartID, a.Name}] = a
		case chartengine.UpdateChartAction:
			for i, v := range a.Values {
				require.False(t, v.IsEmpty)
				d, ok := dims[[2]string{a.ChartID, v.Name}]
				require.True(t, ok)
				m := d.ChartMeta
				rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%v\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					role, a.ChartID, m.Context, labels[a.ChartID], m.Family, m.Title, m.Type, m.Units, m.Priority,
					i, v.Name, d.Algorithm, d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64))
			}
		}
	}
	require.NotEmpty(t, rows, role)
	return rows
}

func TestCollector_OperationLifecycle(t *testing.T) {
	const role = "yb.tabletserver"
	rpc := func(service string, n int) string {
		return sampleText("handler_latency_yb_tserver_"+service+"_Read_count", role, n)
	}
	other := sampleText("hybrid_clock_skew", role, 7)
	c, respond := newTestCollector(t, rpc("TabletServerService", 4))
	require.NoError(t, c.Check(t.Context()))
	poll := newPoller(t, c)

	// Detection sees the operation, but none of its readings survive to the first poll.
	respond(other)
	ids := map[string]bool{}
	for _, action := range poll().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Equal(t, map[string]string{"operation": "Read"}, a.Labels)
			ids[a.ChartID] = true
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				assert.True(t, v.IsEmpty)
			}
		}
	}
	require.NotEmpty(t, ids)
	first := c.ChartTemplateSet()

	// The same method on a newly discovered service has its own charts.
	respond(rpc("TabletServerService", 11) + rpc("OtherService", 22))
	values := map[int64]bool{}
	for _, action := range poll().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			require.False(t, ids[a.ChartID], "existing service recreated")
			ids[a.ChartID] = true
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					values[v.Int64] = true
				}
			}
		}
	}
	assert.Equal(t, map[int64]bool{11: true, 22: true}, values)
	current := c.ChartTemplateSet()
	require.NotSame(t, first, current)

	// Retain every definition without replaying samples beyond default store retention.
	respond(other)
	for range 25 {
		updated := make(map[string]bool)
		for _, action := range poll().Actions {
			a, ok := action.(chartengine.UpdateChartAction)
			require.True(t, ok, "unexpected action %T", action)
			updated[a.ChartID] = true
			for _, v := range a.Values {
				assert.True(t, v.IsEmpty)
			}
		}
		require.Equal(t, ids, updated)
	}
	respond(sampleText("handler_latency_yb_tserver_TabletServerService_Read_sum", role, 42))
	var recovered []int64
	for _, action := range poll().Actions {
		a, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok)
		for _, v := range a.Values {
			if !v.IsEmpty {
				recovered = append(recovered, v.Int64)
			}
		}
	}
	assert.Equal(t, []int64{42}, recovered)
	assert.Same(t, current, c.ChartTemplateSet())
}
