// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The expected queries are complete: nothing reads or locks a view that its owner could replace.
func TestFunctions_UntrustedStatsOwner(t *testing.T) {
	src := pgssSource
	src.untrustedOwner = "role app owns schema extensions"
	src.hasInfo = true
	assertRefused := func(t *testing.T, resp *funcapi.FunctionResponse) {
		t.Helper()
		assert.Equal(t, 503, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, "pg_stat_statements is not read: role app owns schema extensions and could")
	}

	t.Run("Top Queries", func(t *testing.T) {
		r, mock := newMockRouter(t)
		// MethodParams falls back to the declared options. Handle checks again and reports why.
		for range 2 {
			expectStatsSource(mock, src)
		}
		// Top Queries ignores a failed read of this view, so an unexpected one would not fail the request.
		mock.ExpectQuery(statsInfoView)
		assertRefused(t, callInFrameworkOrder(context.Background(), r, topQueriesMethodID))
		require.ErrorContains(t, mock.ExpectationsWereMet(), statsInfoView, "only the read of this view is left")
	})

	t.Run("Query Plan", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.expectVersion("170002")
		pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true, "1.11")
		pt.mock.ExpectRollback()
		assertRefused(t, pt.handle(funcapi.RawMethodRequest{}))
		assert.Empty(t, pt.databases, "a refused statistics view prevents a target dial")
	})

	t.Run("Query Plan, the owner changes before the lock", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.expectVersion("170002")
		pt.expectProvider(pgssSource, planProviderExtensionOID, planProviderViewOID, true, "1.11")
		pt.expectProviderLock(pgssSource)
		pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true, "1.11")
		pt.mock.ExpectRollback()
		assertRefused(t, pt.handle(funcapi.RawMethodRequest{}))
	})

	t.Run("Query Plan, the owner changes after the lock", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.expectVersion("170002")
		pt.expectVerifiedProvider(pgssSource, pgssColumns111)
		pt.expectRankedRead(500).WillReturnRows(emptyStatementRows(false)).RowsWillBeClosed()
		pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true, "1.11")
		pt.mock.ExpectRollback()
		assertRefused(t, pt.handle(funcapi.RawMethodRequest{}))
	})
}

func viewColumns(names string) map[string]bool {
	cols := make(map[string]bool)
	for _, name := range strings.Fields(names) {
		cols[name] = true
	}
	return cols
}

const preferredStatsProviderPattern = `FROM pg_catalog\.pg_extension e .*ORDER BY \(e\.extname OPERATOR\(pg_catalog\.=\) 'pg_stat_monitor'\) DESC LIMIT 1`

func expectStatsSource(mock sqlmock.Sqlmock, src statsView) {
	rows := sqlmock.NewRows([]string{"extname", "nspname", "untrusted_owner", "exists"})
	if src.found() {
		rows.AddRow(string(src.name), src.schema, src.untrustedOwner, src.hasInfo)
	}
	mock.ExpectQuery(preferredStatsProviderPattern).WillReturnRows(rows)
}

func expectViewColumns(mock sqlmock.Sqlmock, src statsView, view map[string]bool) {
	rows := sqlmock.NewRows([]string{"column_name"})
	for name := range view {
		rows.AddRow(name)
	}
	mock.ExpectQuery(`information_schema`).WithArgs(src.schema, string(src.name)).WillReturnRows(rows)
}

// expectRetainedBuckets answers the read of the pg_stat_monitor settings that follows the read of its columns.
func expectRetainedBuckets(mock sqlmock.Sqlmock, seconds int64) {
	mock.ExpectQuery(`pg_stat_monitor\.pgsm_max_buckets`).WillReturnRows(sqlmock.NewRows([]string{"seconds"}).AddRow(seconds))
}

// View columns as information_schema lists them.
var (
	pgssColumns17 = viewColumns("userid dbid queryid query calls total_time min_time max_time mean_time stddev_time " +
		"rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit local_blks_read " +
		"local_blks_dirtied local_blks_written temp_blks_read temp_blks_written blk_read_time blk_write_time")
	pgssColumns18 = viewColumns("userid dbid queryid query plans total_plan_time min_plan_time max_plan_time " +
		"mean_plan_time stddev_plan_time calls total_exec_time min_exec_time max_exec_time mean_exec_time " +
		"stddev_exec_time rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit " +
		"local_blks_read local_blks_dirtied local_blks_written temp_blks_read temp_blks_written blk_read_time " +
		"blk_write_time wal_records wal_fpi wal_bytes")
	pgssColumns111 = viewColumns("userid dbid toplevel queryid query plans total_plan_time min_plan_time " +
		"max_plan_time mean_plan_time stddev_plan_time calls total_exec_time min_exec_time max_exec_time " +
		"mean_exec_time stddev_exec_time rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written " +
		"local_blks_hit local_blks_read local_blks_dirtied local_blks_written temp_blks_read temp_blks_written " +
		"shared_blk_read_time shared_blk_write_time local_blk_read_time local_blk_write_time temp_blk_read_time " +
		"temp_blk_write_time wal_records wal_fpi wal_bytes jit_functions jit_generation_time jit_inlining_count " +
		"jit_inlining_time jit_optimization_count jit_optimization_time jit_emission_count jit_emission_time " +
		"jit_deform_count jit_deform_time stats_since minmax_stats_since")
	pgsmColumns11 = viewColumns("bucket bucket_start_time userid datname client_ip queryid toplevel top_queryid " +
		"query comments planid query_plan top_query application_name relations cmd_type cmd_type_text elevel sqlcode " +
		"message calls total_exec_time min_exec_time max_exec_time mean_exec_time stddev_exec_time rows_retrieved " +
		"plans_calls total_plan_time min_plan_time max_plan_time mean_plan_time stddev_plan_time shared_blks_hit " +
		"shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit local_blks_read local_blks_dirtied " +
		"local_blks_written temp_blks_read temp_blks_written blk_read_time blk_write_time resp_calls cpu_user_time " +
		"cpu_sys_time wal_records wal_fpi wal_bytes state_code state")
	pgsmColumns24 = viewColumns("bucket bucket_start_time userid username dbid datname client_ip pgsm_query_id " +
		"queryid toplevel top_queryid query comments planid query_plan top_query application_name relations cmd_type " +
		"cmd_type_text elevel sqlcode message calls total_exec_time min_exec_time max_exec_time mean_exec_time " +
		"stddev_exec_time rows shared_blks_hit shared_blks_read shared_blks_dirtied shared_blks_written local_blks_hit " +
		"local_blks_read local_blks_dirtied local_blks_written temp_blks_read temp_blks_written shared_blk_read_time " +
		"shared_blk_write_time local_blk_read_time local_blk_write_time temp_blk_read_time temp_blk_write_time " +
		"resp_calls cpu_user_time cpu_sys_time wal_records wal_fpi wal_bytes bucket_done plans total_plan_time " +
		"min_plan_time max_plan_time mean_plan_time stddev_plan_time jit_functions jit_generation_time " +
		"jit_inlining_count jit_inlining_time jit_optimization_count jit_optimization_time jit_emission_count " +
		"jit_emission_time jit_deform_count jit_deform_time stats_since minmax_stats_since")
)

var (
	pgssSource = statsView{name: extPgStatStatements, schema: "extensions"}
	pgsmSource = statsView{name: extPgStatMonitor, schema: "public"}
)
