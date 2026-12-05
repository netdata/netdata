// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// topQueriesColumnSet creates a ColumnSet from a slice of statementColumn.
func topQueriesColumnSet(cols []statementColumn) funcapi.ColumnSet[statementColumn] {
	return funcapi.Columns(cols, func(c statementColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// topQueriesColumns defines every top-queries column. Order matters: it is the column index in the response.
var topQueriesColumns = []statementColumn{
	// Identity and names
	{ColumnMeta: funcapi.ColumnMeta{Name: "rowId", Tooltip: "Row ID", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, UniqueKey: true}, agg: aggRowID},
	{ColumnMeta: funcapi.ColumnMeta{Name: "queryid", Tooltip: "Query ID", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"queryid"}, agg: aggKey, format: "%s::pg_catalog.text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Sticky: true, FullWidth: true}, sources: []string{"query"}, agg: aggLatest},
	{ColumnMeta: funcapi.ColumnMeta{Name: "database", Tooltip: "Database", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, agg: aggCatalog, expr: "d.datname"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "user", Tooltip: "User", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, agg: aggCatalog, expr: "r.rolname"},

	// Executions
	{ColumnMeta: funcapi.ColumnMeta{Name: "calls", Tooltip: "Calls", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"calls"}, agg: aggSum, IsSortOption: true, SortLabel: "Number of Calls"},

	// Execution time (pg_stat_statements before 1.8 names them total_time, mean_time, ...)
	{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Tooltip: "Total Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"total_exec_time", "total_time"}, agg: aggSum, IsSortOption: true, SortLabel: "Total Execution Time", IsDefaultSort: true},
	{ColumnMeta: funcapi.ColumnMeta{Name: "meanTime", Tooltip: "Mean Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryMax}, agg: aggMean, total: "totalTime", count: "calls", IsSortOption: true, SortLabel: "Average Execution Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "minTime", Tooltip: "Min Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMin}, sources: []string{"min_exec_time", "min_time"}, agg: aggMin, count: "calls"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "maxTime", Tooltip: "Max Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"max_exec_time", "max_time"}, agg: aggMax, count: "calls"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "stddevTime", Tooltip: "Stddev Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"stddev_exec_time", "stddev_time"}, agg: aggStddev, total: "totalTime", count: "calls"},

	// Planning
	{ColumnMeta: funcapi.ColumnMeta{Name: "plans", Tooltip: "Plans", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"plans", "plans_calls"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "totalPlanTime", Tooltip: "Total Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"total_plan_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "meanPlanTime", Tooltip: "Mean Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, agg: aggMean, total: "totalPlanTime", count: "plans"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "minPlanTime", Tooltip: "Min Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMin}, sources: []string{"min_plan_time"}, agg: aggMin, count: "plans"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "maxPlanTime", Tooltip: "Max Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"max_plan_time"}, agg: aggMax, count: "plans"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "stddevPlanTime", Tooltip: "Stddev Plan Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"stddev_plan_time"}, agg: aggStddev, total: "totalPlanTime", count: "plans"},

	// Rows
	{ColumnMeta: funcapi.ColumnMeta{Name: "rows", Tooltip: "Rows", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"rows", "rows_retrieved"}, agg: aggSum, IsSortOption: true, SortLabel: "Rows Returned"},

	// Buffers
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksHit", Tooltip: "Shared Blocks Hit", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_hit"}, agg: aggSum, IsSortOption: true, SortLabel: "Shared Blocks Hit (Cache)"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksRead", Tooltip: "Shared Blocks Read", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_read"}, agg: aggSum, IsSortOption: true, SortLabel: "Shared Blocks Read (Disk I/O)"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksDirtied", Tooltip: "Shared Blocks Dirtied", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_dirtied"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sharedBlksWritten", Tooltip: "Shared Blocks Written", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blks_written"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksHit", Tooltip: "Local Blocks Hit", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_hit"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksRead", Tooltip: "Local Blocks Read", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_read"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksDirtied", Tooltip: "Local Blocks Dirtied", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_dirtied"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "localBlksWritten", Tooltip: "Local Blocks Written", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"local_blks_written"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlksRead", Tooltip: "Temp Blocks Read", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blks_read"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlksWritten", Tooltip: "Temp Blocks Written", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blks_written"}, agg: aggSum, IsSortOption: true, SortLabel: "Temp Blocks Written"},

	// Block I/O time (requires track_io_timing; PostgreSQL 17 renamed blk_*_time to shared_blk_*_time)
	{ColumnMeta: funcapi.ColumnMeta{Name: "blkReadTime", Tooltip: "Block Read Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blk_read_time", "blk_read_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "blkWriteTime", Tooltip: "Block Write Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: true, Summary: funcapi.FieldSummarySum}, sources: []string{"shared_blk_write_time", "blk_write_time"}, agg: aggSum},

	// WAL
	{ColumnMeta: funcapi.ColumnMeta{Name: "walRecords", Tooltip: "WAL Records", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"wal_records"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "walFpi", Tooltip: "WAL Full Page Images", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"wal_fpi"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "walBytes", Tooltip: "WAL Bytes", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"wal_bytes"}, agg: aggSum},

	// JIT
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitFunctions", Tooltip: "JIT Functions", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_functions"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitGenerationTime", Tooltip: "JIT Generation Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_generation_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitInliningCount", Tooltip: "JIT Inlining Count", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_inlining_count"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitInliningTime", Tooltip: "JIT Inlining Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_inlining_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitOptimizationCount", Tooltip: "JIT Optimization Count", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_optimization_count"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitOptimizationTime", Tooltip: "JIT Optimization Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_optimization_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitEmissionCount", Tooltip: "JIT Emission Count", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_emission_count"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "jitEmissionTime", Tooltip: "JIT Emission Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"jit_emission_time"}, agg: aggSum},

	// Temp file I/O time
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlkReadTime", Tooltip: "Temp Block Read Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blk_read_time"}, agg: aggSum},
	{ColumnMeta: funcapi.ColumnMeta{Name: "tempBlkWriteTime", Tooltip: "Temp Block Write Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"temp_blk_write_time"}, agg: aggSum},

	// pg_stat_monitor
	{ColumnMeta: funcapi.ColumnMeta{Name: "applicationName", Tooltip: "Application Name", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"application_name"}, agg: aggKey},
	{ColumnMeta: funcapi.ColumnMeta{Name: "clientIp", Tooltip: "Client IP Address", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"client_ip"}, agg: aggKey, format: "%s::pg_catalog.text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cmdType", Tooltip: "Query Type", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: true, Summary: funcapi.FieldSummaryCount, Filter: funcapi.FieldFilterMultiselect, Visualization: funcapi.FieldVisualPill}, sources: []string{"cmd_type_text"}, agg: aggLatest},
	{ColumnMeta: funcapi.ColumnMeta{Name: "comments", Tooltip: "Query Comments", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false}, sources: []string{"comments"}, agg: aggLatestNonEmpty},
	{ColumnMeta: funcapi.ColumnMeta{Name: "relations", Tooltip: "Involved Tables", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false}, sources: []string{"relations"}, agg: aggLatest, format: "pg_catalog.array_to_string(%s, ', ')"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cpuUserTime", Tooltip: "User CPU Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"cpu_user_time"}, agg: aggSum, IsSortOption: true, SortLabel: "User CPU Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cpuSysTime", Tooltip: "System CPU Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummarySum}, sources: []string{"cpu_sys_time"}, agg: aggSum, IsSortOption: true, SortLabel: "System CPU Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "elevel", Tooltip: "Error Level", Type: funcapi.FieldTypeInteger, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Filter: funcapi.FieldFilterRange, Sortable: true, Visible: false, Summary: funcapi.FieldSummaryMax}, sources: []string{"elevel"}, agg: aggErrorLevel},
	{ColumnMeta: funcapi.ColumnMeta{Name: "sqlcode", Tooltip: "SQL Error Code", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"sqlcode"}, agg: aggLatestError},
	{ColumnMeta: funcapi.ColumnMeta{Name: "message", Tooltip: "Error Message", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, FullWidth: true}, sources: []string{"message"}, agg: aggLatestError},
	{ColumnMeta: funcapi.ColumnMeta{Name: "toplevel", Tooltip: "Top-level Statement", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Sortable: true, Visible: false, Filter: funcapi.FieldFilterMultiselect}, sources: []string{"toplevel"}, agg: aggKey, format: "%s::pg_catalog.text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "bucketStartTime", Tooltip: "Oldest Bucket Start Time", Type: funcapi.FieldTypeString, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortDescending, Sortable: true, Visible: false}, sources: []string{"bucket_start_time"}, agg: aggOldestBucket},
}

// topQueriesChartGroups defines chart groupings for columns. These are applied at runtime via decorateTopQueriesColumns.
var topQueriesChartGroups = []struct {
	key          string
	title        string
	columns      []string
	defaultChart bool
}{
	{key: "Calls", title: "Number of Calls", columns: []string{"calls"}, defaultChart: true},
	{key: "Time", title: "Execution Time", columns: []string{"totalTime", "meanTime", "minTime", "maxTime", "stddevTime"}, defaultChart: true},
	{key: "PlanTime", title: "Planning Time", columns: []string{"totalPlanTime", "meanPlanTime", "minPlanTime", "maxPlanTime", "stddevPlanTime"}},
	{key: "Plans", title: "Plans", columns: []string{"plans"}},
	{key: "Rows", title: "Rows Returned", columns: []string{"rows"}},
	{key: "SharedBlocks", title: "Shared Blocks", columns: []string{"sharedBlksHit", "sharedBlksRead", "sharedBlksDirtied", "sharedBlksWritten"}},
	{key: "LocalBlocks", title: "Local Blocks", columns: []string{"localBlksHit", "localBlksRead", "localBlksDirtied", "localBlksWritten"}},
	{key: "TempBlocks", title: "Temp Blocks", columns: []string{"tempBlksRead", "tempBlksWritten"}},
	{key: "IOTime", title: "Block I/O Time", columns: []string{"blkReadTime", "blkWriteTime"}},
	{key: "WALRecords", title: "WAL Records", columns: []string{"walRecords", "walFpi"}},
	{key: "WALBytes", title: "WAL Bytes", columns: []string{"walBytes"}},
	{key: "JITCounts", title: "JIT Counts", columns: []string{"jitFunctions", "jitInliningCount", "jitOptimizationCount", "jitEmissionCount"}},
	{key: "JITTime", title: "JIT Time", columns: []string{"jitGenerationTime", "jitInliningTime", "jitOptimizationTime", "jitEmissionTime"}},
	{key: "TempIOTime", title: "Temp Block I/O Time", columns: []string{"tempBlkReadTime", "tempBlkWriteTime"}},
	// pg_stat_monitor-specific chart groups
	{key: "CPUTime", title: "CPU Time", columns: []string{"cpuUserTime", "cpuSysTime"}},
	{key: "Errors", title: "Error Info", columns: []string{"elevel", "sqlcode", "message"}},
}

// topQueriesLabelColumns defines which columns are available for group-by.
var topQueriesLabelColumns = map[string]bool{
	"database":        true,
	"user":            true,
	"applicationName": true, // pg_stat_monitor only
	"cmdType":         true, // pg_stat_monitor only
}

const topQueriesPrimaryLabel = "database"

// decorateTopQueriesColumns adds label and chart metadata to columns for ColumnSet builders.
func decorateTopQueriesColumns(cols []statementColumn) []statementColumn {
	out := make([]statementColumn, len(cols))
	index := make(map[string]int, len(cols))
	for i, col := range cols {
		out[i] = col
		index[col.Name] = i
	}

	// Mark groupby columns
	for i := range out {
		if topQueriesLabelColumns[out[i].Name] {
			out[i].GroupBy = &funcapi.GroupByOptions{
				IsDefault: out[i].Name == topQueriesPrimaryLabel,
			}
		}
	}

	// Mark chart columns
	for _, group := range topQueriesChartGroups {
		for _, key := range group.columns {
			idx, ok := index[key]
			if !ok {
				continue
			}
			out[idx].Chart = &funcapi.ChartOptions{
				Group:     group.key,
				Title:     group.title,
				IsDefault: group.defaultChart,
			}
		}
	}

	return out
}

// availableColumns returns the columns the source view can provide, with their view columns resolved.
func availableColumns(src statsView, view map[string]bool) ([]statementColumn, error) {
	// information_schema lists only the columns the user holds a privilege on, so a view without any column or
	// without any statistics column is one the user cannot read.
	unreadable := func() error {
		return fmt.Errorf("the monitoring user cannot read %s: grant it SELECT on that view",
			src.qualifiedView())
	}
	if len(view) == 0 {
		return nil, unreadable()
	}
	if databaseKey(view) == "" || !view["userid"] {
		return nil, fmt.Errorf("%s has no database and user columns", src.name)
	}
	firstAvailable := func(candidates []string) string {
		for _, name := range candidates {
			if view[name] {
				return name
			}
		}
		return ""
	}
	resolved := make(map[string]string) // column Name -> view column
	for _, col := range topQueriesColumns {
		if len(col.sources) > 0 {
			resolved[col.Name] = firstAvailable(col.sources)
		}
	}

	var cols []statementColumn
	for _, col := range topQueriesColumns {
		if len(col.sources) > 0 {
			if col.src = resolved[col.Name]; col.src == "" {
				continue
			}
		}
		if col.count != "" {
			if col.countSrc = resolved[col.count]; col.countSrc == "" {
				continue
			}
		}
		if col.total != "" {
			if col.totalSrc = resolved[col.total]; col.totalSrc == "" {
				continue
			}
		}
		if (col.agg == aggErrorLevel || col.agg == aggLatestError) && !view["elevel"] {
			continue
		}
		cols = append(cols, col)
	}
	if resolveSortColumn("", cols) == "" {
		return nil, unreadable()
	}
	return cols, nil
}
