// SPDX-License-Identifier: GPL-3.0-or-later

package collecttest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// NewChartEngine returns a chart engine loaded with the collector's current chart template.
func NewChartEngine(t testing.TB, collector collectorapi.StaticChartTemplateProvider) *chartengine.Engine {
	t.Helper()

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(collector.ChartTemplateYAML()), 1))
	return engine
}

// CollectPlan runs one collection cycle, which must succeed, and returns the committed chart plan for it: the charts
// the cycle creates, updates and removes on the job's own host. Pass the same engine to consecutive calls to follow
// charts across cycles.
func CollectPlan(
	t testing.TB,
	collector interface {
		MetricStore() metrix.CollectorStore
		Collect(context.Context) error
	},
	engine *chartengine.Engine,
) chartengine.Plan {
	t.Helper()

	store := collector.MetricStore()
	managed, ok := metrix.AsCycleManagedStore(store)
	require.True(t, ok, "the collector's metric store does not manage cycles")
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.NoError(t, collector.Collect(context.Background()))
	require.NoError(t, cycle.CommitCycleSuccess())

	attempt, err := engine.PreparePlan(store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
