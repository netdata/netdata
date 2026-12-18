// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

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

// Keep the same planner across polls, including changes to the native template set.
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
		attempt, err := engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{TemplateSet: set})
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return plan
	}
}

// Native templates are built in Go. Review their rendered changes with
// go test ./plugin/go.d/collector/supervisord -run ChartSnapshot -update-chart-snapshot
var updateChartSnapshot = flag.Bool("update-chart-snapshot", false, "rewrite the Supervisord chart snapshot")

func TestCollector_ChartSnapshot(t *testing.T) {
	c := newTestCollector(t, &mockSupervisorClient{info: processFixture()})
	plan := newPoller(t, c)()
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	var rows []string
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			require.Empty(t, a.Labels)
		case chartengine.CreateDimensionAction:
			dims[[2]string{a.ChartID, a.Name}] = a
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				require.False(t, v.IsEmpty)
				d, ok := dims[[2]string{a.ChartID, v.Name}]
				require.True(t, ok)
				m := d.ChartMeta
				rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					a.ChartID, m.Context, m.Family, m.Title, m.Type, m.Units, m.Priority,
					v.Name, d.Algorithm, d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64))
			}
		}
	}
	require.NotEmpty(t, rows)
	slices.Sort(rows)
	const file = "testdata/chart-snapshot.tsv"
	const header = "chart\tcontext\tfamily\ttitle\ttype\tunits\tpriority\t" +
		"dimension\talgorithm\tmultiplier\tdivisor\thidden\tfloat\tvalue\n"
	got := header + strings.Join(rows, "\n") + "\n"
	if *updateChartSnapshot {
		require.NoError(t, os.WriteFile(file, []byte(got), 0o644))
		return
	}
	want, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
}

func TestCollector_GroupLifecycle(t *testing.T) {
	rows := processFixture()
	client := &mockSupervisorClient{}
	c := newTestCollector(t, client)
	poll := newPoller(t, c)
	poll() // Materialize the permanent summary.
	client.info = rows[:1]
	var firstGroup []string
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			firstGroup = append(firstGroup, a.ChartID)
		}
	}
	require.NotEmpty(t, firstGroup)
	client.info = rows
	first := poll()
	initial := c.ChartTemplateSet()

	// Removing only one process should expire its dimensions on the first successful absence.
	var wantDims []string
	for _, action := range first.Actions {
		if d, ok := action.(chartengine.CreateDimensionAction); ok && d.Name == rows[2].name {
			wantDims = append(wantDims, d.ChartID)
		}
	}
	require.NotEmpty(t, wantDims)
	client.info = slices.Delete(slices.Clone(rows), 2, 3)
	var removedDims []string
	for _, action := range poll().Actions {
		if d, ok := action.(chartengine.RemoveDimensionAction); ok {
			assert.Equal(t, rows[2].name, d.Name)
			removedDims = append(removedDims, d.ChartID)
		}
	}
	assert.ElementsMatch(t, wantDims, removedDims)
	assert.Same(t, initial, c.ChartTemplateSet())

	// Replace web without changing the group count. web_worker must survive.
	client.info[0].group = "other"
	var removed []string
	for _, action := range poll().Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			removed = append(removed, a.ChartID)
		}
	}
	assert.ElementsMatch(t, firstGroup, removed)
	assert.NotSame(t, initial, c.ChartTemplateSet())

	client.info = nil
	poll()
	empty := c.ChartTemplateSet()
	for range 2 {
		poll()
		assert.Same(t, empty, c.ChartTemplateSet())
	}
	client.info = rows
	assert.ElementsMatch(t, chartUpdates(first), chartUpdates(poll()))
}

func chartUpdates(plan chartengine.Plan) []chartengine.UpdateChartAction {
	var updates []chartengine.UpdateChartAction
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			updates = append(updates, a)
		}
	}
	return updates
}

func TestMetadataDocumentsCharts(t *testing.T) {
	c := newTestCollector(t, &mockSupervisorClient{info: processFixture()})
	newPoller(t, c)()
	charts := make(map[string]charttpl.Chart)
	for _, entry := range c.ChartTemplateSet().Entries() {
		for _, group := range entry.Groups {
			for _, chart := range group.Charts {
				charts[entry.ContextNamespace+"."+chart.Context] = chart
			}
		}
	}
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	mod, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(mod.Metrics, charts, nil))
}
