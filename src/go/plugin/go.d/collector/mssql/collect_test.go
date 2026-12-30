// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"database/sql/driver"
	"errors"
	"io"
	"strconv"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_Collect(t *testing.T) {
	c, m := mockCollector(t)
	expectIOCycleOn(m, appIORows(1000, 90, 10, 180, 13, 6, 9, 32, 10), agReplica)
	expectAvailabilityGroup(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
	expectAllMetrics(m)

	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))

	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			assert.NotEqual(t, "model_hidden", action.Labels["database"], "internal databases have no charts")
		case chartengine.UpdateChartAction:
			for _, value := range action.Values {
				assert.False(t, value.IsEmpty, "%s %s", action.ChartID, value.Name)
			}
		}
	}

	reader := c.MetricStore().Read()
	for name, want := range map[string][]float64{
		"database_io_operations": {1, 2, 0.4, 0.8},
		"database_io_latency":    {0.5, 0.25, 0.25, 0.25},
	} {
		point, ok := reader.MeasureSet(name, metrix.Labels{
			"database": "AppDB",
		})
		require.True(t, ok, name)
		assert.Equal(t, want, point.Values, name)
	}
	full, ok := reader.MeasureSet("database_time_without_backup", metrix.Labels{"database": "AppDB"})
	require.True(t, ok)
	assert.Equal(t, []float64{70}, full.Values)
	locks, ok := reader.MeasureSet("locks", metrix.Labels{"resource": "OBJECT"})
	require.True(t, ok)
	assert.Equal(t, []float64{32}, locks.Values)
	for name, want := range map[string][]float64{
		"active_sessions":    {1, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		"tasks_waiting":      {6, 11, 4},
		"worker_threads":     {95, 100.0 * 95 / 576},
		"tempdb_space":       {8192, 16384, 24576, 32768, 40960},
		"blocked":            {4},
		"longest_block":      {62.5},
		"oldest_transaction": {725},
		"process_memory":     {352, 440, 80},
		"os_memory":          {765, 235},
		"os_pagefile":        {510, 490},
		"buffer_cache_hit":   {86},
		"buffer_page_life":   {333},
		"memory":             {1024 * 1024, 78 * 1024},
		"memory_pending":     {5},
		"memory_external":    {7},
	} {
		point, ok := reader.MeasureSet(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, want, point.Values, name)
	}
	for _, area := range []struct {
		labels metrix.Labels
		want   map[string]float64
	}{
		{
			want: map[string]float64{
				"user_connections":             15,
				"session_connections_user":     15,
				"session_connections_internal": 26,
				"batch_requests":               502,
				"sql_compilations":             20,
				"sql_recompilations":           9,
				"auto_param_attempts":          15,
				"auto_param_safe":              12,
				"auto_param_failed":            3,
				"sql_errors_user":              52,
				"sql_errors_info":              630,
				"sql_errors_database_offline":  4,
				"sql_errors_kill_connection":   2,
				"page_splits":                  161,
				"buffer_page_reads":            15,
				"buffer_page_writes":           22,
				"buffer_page_lookups":          222,
				"buffer_checkpoint_pages":      25,
				"buffer_lazy_writes":           17,
				"process_page_faults":          4000,
				"cpu_user_ms":                  0,
				"cpu_system_ms":                0,
			},
		},
		{
			labels: metrix.Labels{
				"database": "AppDB",
			},
			want: map[string]float64{
				"database_active_transactions":              13,
				"database_transactions":                     241,
				"database_write_transactions":               84,
				"database_backup_restore_throughput":        555,
				"database_time_without_backup_differential": 50,
				"database_time_without_backup_log":          30,
				"database_data_file_size":                   9000,
				"database_io_stall_read":                    25,
				"database_io_stall_write":                   30,
				"database_log_flushes":                      7,
				"database_log_flushed":                      290,
				"database_log_growths":                      94,
				"database_log_truncations":                  3,
				"database_log_shrinks":                      2,
				"database_log_size_used":                    257 * 1024,
				"database_log_size_free":                    (1024 - 257) * 1024,
				"database_log_percent_used":                 2509, // hundredths of a percent
			},
		},
		{
			labels: metrix.Labels{
				"resource": "OBJECT",
			},
			want: map[string]float64{
				"lock_stats_deadlocks": 9,
				"lock_stats_waits":     20,
				"lock_stats_timeouts":  8,
				"lock_stats_requests":  301,
			},
		},
		{
			labels: metrix.Labels{
				"wait_type":     "PAGEIOLATCH_SH",
				"wait_category": "Buffer IO",
			},
			want: map[string]float64{
				"wait_total_ms":    700,
				"wait_resource_ms": 600,
				"wait_signal_ms":   100,
				"wait_max_ms":      14,
				"wait_tasks":       500,
			},
		},
	} {
		for name, want := range area.want {
			got, ok := reader.Value(name, area.labels)
			require.True(t, ok, name)
			assert.Equal(t, want, got, name)
		}
	}
	database, ok := reader.StateSet("database_state", metrix.Labels{
		"database": "AppDB",
	})
	require.True(t, ok)
	assert.Equal(t, map[string]bool{
		"online":     true,
		"restoring":  false,
		"recovering": false,
		"pending":    false,
		"suspect":    false,
		"emergency":  false,
		"offline":    false,
	}, database.States)
}

// A migration or rollback can change the server behind the same endpoint.
func TestCollector_ServerVersionChanges(t *testing.T) {
	c, m := mockCollector(t)
	deps := functionDeps{
		collector: c,
	}
	for _, major := range []int{16, 15, 16} {
		version := strconv.Itoa(major) + ".0"
		expectRequiredOn(m, sqlServer{version: version, started: serverStart})
		expectOptional(m)
		expectJobInventory(m).WillReturnRows(jobRows())
		expectReplication(m)
		expectLocks(m)

		require.NoError(t, collectCycle(t, c, t.Context()), version)
		assert.Equal(t, mssqlfunc.ServerInfo{
			MajorVersion: major,
		}, deps.ServerInfo())
	}
}

func TestCollector_FailedCycleIsDiscarded(t *testing.T) {
	c, m := mockCollector(t)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	m.ExpectQuery(querySessions).WillReturnError(errors.New("permission denied"))
	require.ErrorContains(t, collectCycle(t, c, t.Context()), "sessions query failed: permission denied")
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("user_connections", nil)
	require.True(t, ok)
	assert.Equal(t, 15.0, value)

	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
}

// SQL Server can close the connection between two cycles, for example in a restart.
func TestCollector_ConnectionClosedBetweenCycles(t *testing.T) {
	for name, closed := range map[string]error{
		"noticed when the query is sent": driver.ErrBadConn,
		"noticed when the reply is read": io.ErrUnexpectedEOF,
	} {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			onlyParts(t, c)
			m.ExpectQuery(querySessions).WillReturnError(closed)
			expectSessions(m, standalone)
			require.NoError(t, collectCycle(t, c, t.Context()))

			for range 2 {
				m.ExpectQuery(querySessions).WillReturnError(closed)
			}
			require.ErrorIs(t, collectCycle(t, c, t.Context()), errConnectionLost)
		})
	}
}

func TestCollector_AgesAreNotNegative(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(mssqlfunc.QueryBlockedSessions).
		WillReturnRows(sqlmock.NewRows([]string{"blocked", "wait_ms"}).AddRow(1, -3))
	m.ExpectQuery(mssqlfunc.QueryOldestTransaction).
		WillReturnRows(sqlmock.NewRows([]string{"age"}).AddRow(-1))

	require.NoError(t, runParts(t, c, "blocked processes", "oldest transaction"))

	for _, name := range []string{"longest_block", "oldest_transaction"} {
		point, ok := c.MetricStore().Read(metrix.ReadRaw()).MeasureSet(name, nil)
		require.True(t, ok, name)
		assert.Equal(t, []float64{0}, point.Values, name)
	}
}

func TestCollector_Replication(t *testing.T) {
	publication := metrix.Labels{
		"publisher_db": "AppDB",
		"publication":  "Pub",
	}

	tests := map[string]struct {
		prepare      func(sqlmock.Sqlmock)
		want         map[string]float64
		wantWarnings map[string]bool
	}{
		"all data": {
			prepare: expectReplication,
			want: map[string]float64{
				"replication_latency_avg":    10,
				"replication_latency_best":   2,
				"replication_latency_worst":  55,
				"replication_agents_running": 4,
				"replication_subscriptions":  11,
			},
			wantWarnings: map[string]bool{
				"expiration":          true,
				"latency":             false,
				"merge_expiration":    true,
				"merge_slow_duration": false,
				"merge_fast_duration": false,
				"merge_fast_speed":    false,
				"merge_slow_speed":    true,
			},
		},
		"no latency measured and no permission on the subscriptions": {
			prepare: func(m sqlmock.Sqlmock) {
				expectReplicationAccess(m, 1, 0)
				m.ExpectQuery(queryReplicationStatus).
					WillReturnRows(publicationRows().AddRow("AppDB", "Pub", 1, 0, 0, 999999, 0, 0))
			},
			want: map[string]float64{
				"replication_latency_avg":    0,
				"replication_latency_best":   0,
				"replication_latency_worst":  0,
				"replication_agents_running": 0,
			},
			wantWarnings: map[string]bool{
				"expiration":          false,
				"latency":             false,
				"merge_expiration":    false,
				"merge_slow_duration": false,
				"merge_fast_duration": false,
				"merge_fast_speed":    false,
				"merge_slow_speed":    false,
			},
		},
		"not a distributor": {
			prepare: func(m sqlmock.Sqlmock) { expectReplicationAccess(m, 0, 0) },
		},
		"result interrupted": {
			prepare: func(m sqlmock.Sqlmock) {
				expectReplicationAccess(m, 1, 1)
				m.ExpectQuery(queryReplicationStatus).WillReturnRows(publicationRows().
					AddRow("AppDB", "Pub", 1, 0, 0, 0, 0, 0).
					RowError(0, errors.New("connection reset")))
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectRequired(m)
			expectOptional(m)
			expectJobInventory(m).WillReturnRows(jobRows())
			test.prepare(m)
			expectLocks(m)

			// Replication is optional, so the cycle succeeds in every case.
			require.NoError(t, collectCycle(t, c, t.Context()))

			reader := c.MetricStore().Read()
			got := make(map[string]float64)
			reader.ForEachSeries(func(metric string, labels metrix.LabelView, value float64) {
				if name, ok := labels.Get("publication"); ok && name == "Pub" {
					got[metric] = value
				}
			})
			warnings, ok := reader.StateSet("replication_warning_status", publication)
			assert.Equal(t, test.wantWarnings != nil, ok)
			assert.Equal(t, test.wantWarnings, warnings.States)
			if test.want == nil {
				test.want = map[string]float64{}
			}
			assert.Equal(t, test.want, got)
		})
	}
}
