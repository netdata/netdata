// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func collectCycle(t testing.TB, c *Collector, ctx context.Context) error {
	t.Helper()
	return runCycle(t, c, ctx, c.Collect)
}

func runCycle(t testing.TB, c *Collector, ctx context.Context, collect func(context.Context) error) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	e, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, e.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return e
}

func planMetrics(t *testing.T, c *Collector, e *chartengine.Engine) chartengine.Plan {
	t.Helper()
	attempt, err := e.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		permissionDenied, missingView bool
		missingCounter                string
	}{
		"ready":                       {},
		"performance counters denied": {permissionDenied: true},
		"instance views unavailable":  {missingView: true},
		"missing batch requests":      {missingCounter: queryBatchRequests},
		"missing errors":              {missingCounter: querySQLErrors},
		"missing page splits":         {missingCounter: queryAccessMethods},
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			m.ExpectQuery(queryVersion).
				WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow("16.0", 3))
			for _, query := range []string{queryBatchRequests, querySQLErrors, queryAccessMethods} {
				q := m.ExpectQuery(query)
				if tc.permissionDenied {
					q.WillReturnError(errors.New("access denied"))
					break
				}
				rows := sqlmock.NewRows([]string{"value"})
				if tc.missingCounter == query {
					q.WillReturnRows(rows)
					break
				}
				q.WillReturnRows(rows.AddRow(313))
			}
			if !tc.permissionDenied && tc.missingCounter == "" {
				views := m.ExpectExec(queryCheckInstanceViews)
				if tc.missingView {
					views.WillReturnError(errors.New("missing view"))
				} else {
					views.WillReturnResult(sqlmock.NewResult(0, 0))
				}
			}
			err := c.Check(t.Context())
			if tc.missingCounter != "" {
				require.ErrorIs(t, err, sql.ErrNoRows)
				return
			}
			if tc.permissionDenied {
				require.ErrorContains(t, err, "access denied")
				return
			}
			if tc.missingView {
				require.ErrorContains(t, err, "missing view")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, 16, c.currentMajorVersion())
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			m.ExpectQuery(queryHadrEnabled).WillReturnRows(sqlmock.NewRows([]string{"enabled"}).AddRow(1))
			expectAllMetrics(m)
			require.NoError(t, collectCycle(t, c, t.Context()))
			v, ok := c.MetricStore().Read().Value("batch_requests", nil)
			require.True(t, ok)
			assert.Equal(t, 502.0, v)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	plan := planMetrics(t, c, newEngine(t, c))
	templates, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	measured := map[string][]string{}
	contexts := map[string]string{}
	for _, a := range plan.Actions {
		switch a := a.(type) {
		case chartengine.CreateChartAction:
			contexts[a.ChartID] = a.Meta.Context
			assert.NotEqual(t, "model_hidden", a.Labels["database"])
			assert.NotContains(t, a.Labels, "measure_field")
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					measured[contexts[a.ChartID]] = append(measured[contexts[a.ChartID]], v.Name)
				}
			}
		}
	}
	for ctx, chart := range templates {
		dims, static, err := collecttest.ChartDimensionNames(chart, nil)
		require.NoError(t, err)
		require.True(t, static, ctx)
		assert.ElementsMatch(t, dims, measured[ctx], ctx)
	}
	reader := c.MetricStore().Read()
	for name, want := range map[string]float64{
		"user_connections": 15, "session_connections_internal": 26, "batch_requests": 502,
		"buffer_cache_hit_ratio": 86, "memory_total": 1024 * 1024, "memory_connection": 78 * 1024,
	} {
		got, ok := reader.Value(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, want, got, name)
	}
	warnings, ok := reader.StateSet(
		"replication_warning_status",
		metrix.Labels{"publisher_db": "AppDB", "publication": "Pub"},
	)
	require.True(t, ok)
	assert.Equal(t, map[string]bool{"expiration": true, "latency": false, "merge_expiration": true,
		"merge_slow_duration": false, "merge_fast_duration": false, "merge_fast_speed": false, "merge_slow_speed": true}, warnings.States)
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	m.ExpectQuery(queryUserConnections).WillReturnRows(sqlmock.NewRows([]string{"user", "system"}).AddRow(999, 20))
	m.ExpectQuery(queryBlockedProcesses).WillReturnError(errors.New("permission denied"))
	require.ErrorContains(t, collectCycle(t, c, t.Context()), "permission denied")
	assert.EqualValues(t, 1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("user_connections", nil)
	require.True(t, ok)
	assert.Equal(t, 15.0, value)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Cancel(t *testing.T) {
	c := New()
	c.DSN = "sqlserver://127.0.0.1:0"
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)
}
