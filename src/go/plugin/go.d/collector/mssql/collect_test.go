// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_Collect(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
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
				"user_connections":             15,
				"session_connections_user":     15,
				"session_connections_internal": 26,
				"blocked_processes":            4,
				"batch_requests":               502,
				"sql_compilations":             20,
				"sql_recompilations":           9,
				"auto_param_attempts":          15,
				"auto_param_safe":              12,
				"auto_param_failed":            3,
				"sql_errors_total":             52,
				"page_splits":                  161,
				"buffer_cache_hit_ratio":       86,
				"buffer_page_life_expectancy":  333,
				"buffer_page_reads":            15,
				"buffer_page_writes":           22,
				"buffer_page_lookups":          222,
				"buffer_checkpoint_pages":      25,
				"buffer_lazy_writes":           17,
				"memory_total":                 1024 * 1024,
				"memory_connection":            78 * 1024,
				"memory_pending_grants":        5,
				"memory_external_benefit":      7,
				"process_memory_resident":      352,
				"process_memory_virtual":       440,
				"process_memory_utilization":   80,
				"process_page_faults":          4000,
				"os_memory_used":               765,
				"os_memory_available":          235,
				"os_pagefile_used":             510,
				"os_pagefile_available":        490,
				"schedulers_online":            8,
				"scheduler_runnable_tasks":     19,
				"scheduler_runnable_tasks_max": 6,
				"scheduler_work_queue":         3,
				"scheduler_active_workers":     37,
				"scheduler_current_workers":    61,
			},
		},
		{
			labels: metrix.Labels{
				"database": "AppDB",
			},
			want: map[string]float64{
				"database_active_transactions":       13,
				"database_transactions":              241,
				"database_write_transactions":        84,
				"database_backup_restore_throughput": 555,
				"database_data_file_size":            9000,
				"database_io_stall_read":             25,
				"database_io_stall_write":            30,
				"database_log_flushes":               7,
				"database_log_flushed":               290,
				"database_log_growths":               94,
				"database_log_truncations":           3,
				"database_log_shrinks":               2,
				"database_log_size_used":             257 * 1024,
				"database_log_size_free":             (1024 - 257) * 1024,
				"database_log_percent_used":          2509, // hundredths of a percent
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

func TestCollector_FailedCycleIsDiscarded(t *testing.T) {
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	m.ExpectQuery(querySessions).WillReturnRows(sqlmock.NewRows([]string{"user", "system"}).AddRow(999, 20))
	m.ExpectQuery(queryBlockedProcesses).WillReturnError(errors.New("permission denied"))
	require.ErrorContains(t, collectCycle(t, c, t.Context()), "blocked processes query failed: permission denied")
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("user_connections", nil)
	require.True(t, ok)
	assert.Equal(t, 15.0, value)

	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))
}

func TestCollector_Schedulers(t *testing.T) {
	tests := map[string]struct {
		rows    *sqlmock.Rows
		err     error
		wantErr string
		want    map[string]float64
	}{
		"idle instance has empty queues": {
			rows: schedulerRows().AddRow(4, 0, 0, 0, 5, 12),
			want: map[string]float64{
				"schedulers_online":            4,
				"scheduler_runnable_tasks":     0,
				"scheduler_runnable_tasks_max": 0,
				"scheduler_work_queue":         0,
				"scheduler_active_workers":     5,
				"scheduler_current_workers":    12,
			},
		},
		"denied query discards the cycle": {
			err:     errors.New("permission denied"),
			wantErr: "schedulers query failed: permission denied",
			want: map[string]float64{
				"schedulers_online":            8,
				"scheduler_runnable_tasks":     19,
				"scheduler_runnable_tasks_max": 6,
				"scheduler_work_queue":         3,
				"scheduler_active_workers":     37,
				"scheduler_current_workers":    61,
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			expectServer(m, "16.0", 1)
			expectAllMetrics(m)
			require.NoError(t, collectCycle(t, c, t.Context()))

			expectInstanceCounters(m)
			query := m.ExpectQuery(querySchedulers)
			if tc.err != nil {
				query.WillReturnError(tc.err)
				require.ErrorContains(t, collectCycle(t, c, t.Context()), tc.wantErr)
			} else {
				query.WillReturnRows(tc.rows)
				expectDatabases(m)
				expectLocks(m)
				expectWaits(m)
				expectOptional(m)
				require.NoError(t, collectCycle(t, c, t.Context()))
			}

			reader := c.MetricStore().Read(metrix.ReadRaw())
			for metric, want := range tc.want {
				got, ok := reader.Value(metric, nil)
				require.True(t, ok, metric)
				assert.Equal(t, want, got, metric)
			}

			if tc.err != nil {
				expectAllMetrics(m)
				require.NoError(t, collectCycle(t, c, t.Context()), "the next cycle recovers")
			}
		})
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
			expectServer(m, "16.0", 0)
			expectRequired(m)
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
