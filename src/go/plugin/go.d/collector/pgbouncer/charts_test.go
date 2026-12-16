// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_DatabaseCharts(t *testing.T) {
	// A database name can start with the suffix of another chart's context.
	names := []string{"app", "time_app", "utilization_app"}
	c, mock := mockCollector(t)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	expectDatabases(t, mock, "app | shared\ntime_app | shared\nutilization_app | orders", "")
	plan := collectPlan(t, c, newEngine(t, c))

	got := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			got[a.Meta.Context] = append(got[a.Meta.Context], a.Labels["database"])
		}
	}
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	for ctx, chart := range charts {
		if chart.Instances != nil {
			assert.ElementsMatch(t, names, got[ctx], ctx)
		}
	}
}

func TestCollector_DatabaseLifecycle(t *testing.T) {
	c, mock := mockCollector(t)
	engine := newEngine(t, c)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	expectDatabases(t, mock, "app | primary", "")
	require.NoError(t, c.Check(t.Context()))

	// Only STATS still knows about app on the first poll. Keep its known backend.
	expectDatabases(t, mock, "app_test | staging", "app | 11")
	first := collectPlan(t, c, engine)
	var ids []string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["database"] == "app" {
			assert.Equal(t, map[string]string{"database": "app", "postgres_database": "primary"}, a.Labels)
			ids = append(ids, a.ChartID)
		}
	}
	require.NotEmpty(t, ids)
	labels := metrix.Labels{"database": "app", "postgres_database": "primary"}

	// A late query failure must publish neither the new counters nor a changed backend.
	mockExpect(t, mock, queryShowConfig, dataVer1170Config)
	mockExpect(t, mock, queryShowDatabases, []byte("name | database\napp | other"))
	mockExpect(t, mock, queryShowStats, []byte("database | total_query_count\napp | 22"))
	failure := errors.New("pools unavailable")
	mock.ExpectQuery(queryShowPools).WillReturnError(failure)
	require.ErrorIs(t, collectCycle(t, c, t.Context()), failure)
	old := c.MetricStore().Read(metrix.ReadRaw())
	assert.Equal(t, metrix.CollectStatusFailed, old.CollectMeta().LastAttemptStatus)
	value, ok := old.Value("total_query_count", labels)
	require.True(t, ok)
	assert.Equal(t, 11.0, value)

	expectDatabases(t, mock, "app_test | staging", "app | 33")
	recovered := collectPlan(t, c, engine)
	for _, action := range recovered.Actions {
		switch action.(type) {
		case chartengine.RemoveChartAction, chartengine.CreateChartAction, chartengine.UpdateChartLabelsAction:
			t.Fatalf("unexpected chart change after failed poll: %v", action)
		}
	}
	value, ok = c.MetricStore().Read().Value("total_query_count", labels)
	require.True(t, ok)
	assert.Equal(t, 33.0, value)

	// Retire only app on the first successful absence. Continue past store retention.
	for i := range 12 {
		expectDatabases(t, mock, "app_test | staging", "")
		var removed []string
		for _, action := range collectPlan(t, c, engine).Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				removed = append(removed, a.ChartID)
			}
		}
		if i == 0 {
			assert.ElementsMatch(t, ids, removed)
		} else {
			assert.Empty(t, removed)
		}
	}
	_, ok = c.MetricStore().Read(metrix.ReadRaw()).Value("total_query_count", labels)
	assert.False(t, ok)

	expectDatabases(t, mock, "app_test | staging\napp | replacement", "app | 1")
	var created []string
	for _, action := range collectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			assert.Equal(t, map[string]string{"database": "app", "postgres_database": "replacement"}, a.Labels)
			created = append(created, a.ChartID)
		}
	}
	assert.ElementsMatch(t, ids, created)
}

func expectDatabases(t *testing.T, mock sqlmock.Sqlmock, databases, stats string) {
	t.Helper()
	mockExpect(t, mock, queryShowConfig, dataVer1170Config)
	mockExpect(t, mock, queryShowDatabases, []byte("name | database\n"+databases))
	mockExpect(t, mock, queryShowStats, []byte("database | total_query_count\n"+stats))
	mockExpect(t, mock, queryShowPools, []byte("database | user | cl_active"))
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t, c, t.Context()))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
