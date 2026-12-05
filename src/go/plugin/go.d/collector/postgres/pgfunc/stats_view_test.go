// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"strings"

	"github.com/DATA-DOG/go-sqlmock"
)

func viewColumns(names string) map[string]bool {
	cols := make(map[string]bool)
	for _, name := range strings.Fields(names) {
		cols[name] = true
	}
	return cols
}

const preferredStatsProviderPattern = `FROM pg_catalog\.pg_extension e .*ORDER BY \(e\.extname OPERATOR\(pg_catalog\.=\) 'pg_stat_monitor'\) DESC LIMIT 1`

func expectStatsSource(mock sqlmock.Sqlmock, src queryStatsSource) {
	rows := sqlmock.NewRows([]string{"extname", "nspname"})
	if src.found() {
		rows.AddRow(string(src.name), src.schema)
	}
	mock.ExpectQuery(preferredStatsProviderPattern).WillReturnRows(rows)
}

func expectViewColumns(mock sqlmock.Sqlmock, src queryStatsSource, view map[string]bool) {
	rows := sqlmock.NewRows([]string{"column_name"})
	for name := range view {
		rows.AddRow(name)
	}
	mock.ExpectQuery(`information_schema`).WithArgs(src.schema, string(src.name)).WillReturnRows(rows)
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
	pgssSource = queryStatsSource{name: queryStatsSourcePgStatStatements, schema: "extensions"}
	pgsmSource = queryStatsSource{name: queryStatsSourcePgStatMonitor, schema: "public"}
)
