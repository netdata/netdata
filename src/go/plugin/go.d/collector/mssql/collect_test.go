// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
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
	// The latency of I/O needs an earlier read of the counters.
	m.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(serverStart, 15, 26, "16.0", 3))
	m.ExpectQuery(queryDatabaseIO).
		WillReturnRows(databaseIORows().AddRow(5, "AppDB", 90, 10, 180, 13, 6, 9, 32, 10))
	require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
		return runInOrder(ctx, c.collectSessions, c.collectDatabaseIO)
	}))
	expectHadrEnabled(m, 1)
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
	for _, area := range []struct {
		labels metrix.Labels
		want   map[string]float64
	}{
		{
			want: map[string]float64{
				"user_connections":              15,
				"session_connections_user":      15,
				"session_connections_internal":  26,
				"blocked_processes":             4,
				"longest_block_duration":        62.5,
				"oldest_transaction_age":        725,
				"batch_requests":                502,
				"sql_compilations":              20,
				"sql_recompilations":            9,
				"auto_param_attempts":           15,
				"auto_param_safe":               12,
				"auto_param_failed":             3,
				"sql_errors_total":              52,
				"page_splits":                   161,
				"buffer_cache_hit_ratio":        86,
				"buffer_page_life_expectancy":   333,
				"buffer_page_reads":             15,
				"buffer_page_writes":            22,
				"buffer_page_lookups":           222,
				"buffer_checkpoint_pages":       25,
				"buffer_lazy_writes":            17,
				"memory_total":                  1024 * 1024,
				"memory_connection":             78 * 1024,
				"memory_pending_grants":         5,
				"memory_external_benefit":       7,
				"process_memory_resident":       352,
				"process_memory_virtual":        440,
				"process_memory_utilization":    80,
				"process_page_faults":           4000,
				"os_memory_used":                765,
				"os_memory_available":           235,
				"os_pagefile_used":              510,
				"os_pagefile_available":         490,
				"active_sessions_cpu":           1,
				"active_sessions_lock":          2,
				"active_sessions_buffer_io":     0,
				"cpu_user_ms":                   9100,
				"cpu_system_ms":                 1200,
				"tasks_waiting_cpu":             6,
				"tasks_waiting_worker_thread":   11,
				"worker_threads_active":         95,
				"worker_threads_limit":          576,
				"tempdb_space_user_objects":     8192,
				"tempdb_space_internal_objects": 16384,
				"tempdb_space_version_store":    24576,
				"tempdb_space_other":            32768,
				"tempdb_space_free":             40960,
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
				"database_time_without_backup_full":         70,
				"database_time_without_backup_differential": 50,
				"database_time_without_backup_log":          30,
				"database_data_file_size":                   9000,
				"database_io_stall_read":                    25,
				"database_io_stall_write":                   30,
				"database_io_operations_data_read":          100,
				"database_io_operations_data_write":         200,
				"database_io_operations_log_read":           10,
				"database_io_operations_log_write":          40,
				"database_io_latency_data_read":             0.5,
				"database_io_latency_data_write":            0.25,
				"database_io_latency_log_read":              0.25,
				"database_io_latency_log_write":             0.25,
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
				"locks_count":          32,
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
	expectHadrEnabled(m, 0)
	deps := functionDeps{collector: c}
	for _, major := range []int{16, 15, 16} {
		version := strconv.Itoa(major) + ".0"
		expectRequiredOn(m, version)
		expectOptional(m)
		m.ExpectQuery(queryJobs).WillReturnRows(jobRows())
		expectReplication(m)

		require.NoError(t, collectCycle(t, c, t.Context()), version)
		assert.Equal(t, mssqlfunc.ServerInfo{MajorVersion: major}, deps.ServerInfo())
		age, ok := c.MetricStore().Read().Value("oldest_transaction_age", nil)
		require.True(t, ok)
		assert.Equal(t, 725.0, age)
	}
}

func TestCollector_FailedCycleIsDiscarded(t *testing.T) {
	c, m := mockCollector(t)
	expectHadrEnabled(m, 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	m.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(serverStart, 999, 20, "16.0", 3))
	m.ExpectQuery(mssqlfunc.QueryBlockedSessions).WillReturnError(errors.New("permission denied"))
	require.ErrorContains(t, collectCycle(t, c, t.Context()), "blocked processes query failed: permission denied")
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("user_connections", nil)
	require.True(t, ok)
	assert.Equal(t, 15.0, value)

	m.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(serverStart, 999, 20, "16.0", 3))
	m.ExpectQuery(mssqlfunc.QueryBlockedSessions).
		WillReturnRows(sqlmock.NewRows([]string{"blocked", "wait_ms"}).AddRow(1, 90000))
	m.ExpectQuery(c.currentServerInfo().forDiagnostics().OldestTransactionQuery()).
		WillReturnError(errors.New("permission denied"))
	require.ErrorContains(t, collectCycle(t, c, t.Context()), "oldest transaction query failed: permission denied")
	value, ok = c.MetricStore().Read(metrix.ReadRaw()).Value("longest_block_duration", nil)
	require.True(t, ok)
	assert.Equal(t, 62.5, value)

	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
}

func TestCollector_AgesAreNotNegative(t *testing.T) {
	c, m := mockCollector(t)
	m.ExpectQuery(mssqlfunc.QueryBlockedSessions).
		WillReturnRows(sqlmock.NewRows([]string{"blocked", "wait_ms"}).AddRow(1, -3))
	m.ExpectQuery(c.currentServerInfo().forDiagnostics().OldestTransactionQuery()).
		WillReturnRows(sqlmock.NewRows([]string{"age"}).AddRow(-1))

	require.NoError(t, runCycle(t, c, t.Context(), func(ctx context.Context) error {
		return errors.Join(c.collectBlockedProcesses(ctx), c.collectOldestTransaction(ctx))
	}))

	for _, name := range []string{"longest_block_duration", "oldest_transaction_age"} {
		value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value(name, nil)
		require.True(t, ok, name)
		assert.Zero(t, value, name)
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
		"no latency measured and no subscriptions": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryReplicationStatus).
					WillReturnRows(publicationRows().AddRow("AppDB", "Pub", 1, 0, 0, 999999, 0, 0))
				m.ExpectQuery(querySubscriptionCount).WillReturnError(errors.New("denied"))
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
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryReplicationStatus).WillReturnError(errors.New("invalid object name"))
			},
		},
		"result interrupted": {
			prepare: func(m sqlmock.Sqlmock) {
				m.ExpectQuery(queryReplicationStatus).WillReturnRows(publicationRows().
					AddRow("AppDB", "Pub", 1, 0, 0, 0, 0, 0).
					RowError(0, errors.New("connection reset")))
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectHadrEnabled(m, 0)
			expectRequired(m)
			expectOptional(m)
			m.ExpectQuery(queryJobs).WillReturnRows(jobRows())
			test.prepare(m)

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
