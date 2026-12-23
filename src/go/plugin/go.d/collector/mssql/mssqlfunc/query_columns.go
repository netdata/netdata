// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	paramSort          = "__sort"
	maxQueryTextLength = 4096
)

// statsSource identifies the server-side statistics store behind a row of query statistics.
type statsSource string

const (
	statsSourceQueryStore statsSource = "query-store"
	statsSourcePlanCache  statsSource = "plan-cache"
)

// queryColumn embeds funcapi.ColumnMeta and adds MSSQL-specific fields.
type queryColumn struct {
	funcapi.ColumnMeta
	DBColumn       string // Column name in sys.query_store_runtime_stats
	CacheColumn    string // Column name in sys.dm_exec_query_stats; empty when the plan cache has no equivalent
	IsMicroseconds bool   // Needs microseconds to milliseconds conversion
	sortOpt        bool   // Show in sort dropdown
	sortLbl        string // Label for sort option
	defaultSort    bool   // Is this the default sort option
	IsIdentity     bool   // Is this an identity column (query_hash, query_text, etc.)
	NeedsAvg       bool   // Needs weighted average calculation (avg_* columns)
	expression     string // SQL over the aggregated rows of Query Store, instead of the one that DBColumn implies
}

// queryColumns defines ALL possible columns, keyed to both statistics sources.
// A column is offered only when the active source exposes its backing column, which is
// probed at runtime, so version and service-pack differences resolve themselves.
// Query Store-only columns (no CacheColumn): every stdev_*, memory grant, log bytes and
// tempdb metric. The plan cache has no standard deviation, and its memory-grant columns
// measure a different quantity in different units than Query Store reports.
var queryColumns = []queryColumn{
	// Identity columns - always available
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "queryHash",
		Tooltip:   "Query Hash",
		Type:      funcapi.FieldTypeString,
		Visible:   false,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
		UniqueKey: true,
	}, DBColumn: "query_hash", IsIdentity: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "query",
		Tooltip:   "Query",
		Type:      funcapi.FieldTypeString,
		Visible:   true,
		Transform: funcapi.FieldTransformSQL,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
		Sticky:    true,
		FullWidth: true,
	}, DBColumn: "query_sql_text", IsIdentity: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "database",
		Tooltip:   "Database",
		Type:      funcapi.FieldTypeString,
		Visible:   true,
		Transform: funcapi.FieldTransformNone,
		Sort:      funcapi.FieldSortAscending,
		Summary:   funcapi.FieldSummaryCount,
		Filter:    funcapi.FieldFilterMultiselect,
	}, DBColumn: "database_name", IsIdentity: true},

	// Execution count - always available
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "calls",
		Tooltip:   "Calls",
		Type:      funcapi.FieldTypeInteger,
		Visible:   true,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummarySum,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "count_executions", CacheColumn: "execution_count", sortOpt: true, sortLbl: "Top queries by Number of Calls"},

	// Duration metrics (microseconds -> milliseconds) - SQL 2016+
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "totalTime",
		Tooltip:       "Total Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       true,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummarySum,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_duration", CacheColumn: "total_elapsed_time", IsMicroseconds: true, sortOpt: true, sortLbl: "Top queries by Total Execution Time", defaultSort: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgTime",
		Tooltip:       "Avg Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       true,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_duration", CacheColumn: "total_elapsed_time", IsMicroseconds: true, NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Execution Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "lastTime",
		Tooltip:       "Last Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "last_duration", CacheColumn: "last_elapsed_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "minTime",
		Tooltip:       "Min Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMin,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "min_duration", CacheColumn: "min_elapsed_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "maxTime",
		Tooltip:       "Max Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "max_duration", CacheColumn: "max_elapsed_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "stdevTime",
		Tooltip:       "StdDev Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "stdev_duration", IsMicroseconds: true},

	// CPU time metrics (microseconds -> milliseconds)
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgCpu",
		Tooltip:       "Avg CPU",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       true,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_cpu_time", CacheColumn: "total_worker_time", IsMicroseconds: true, NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average CPU Time"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "lastCpu",
		Tooltip:       "Last CPU",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "last_cpu_time", CacheColumn: "last_worker_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "minCpu",
		Tooltip:       "Min CPU",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMin,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "min_cpu_time", CacheColumn: "min_worker_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "maxCpu",
		Tooltip:       "Max CPU",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "max_cpu_time", CacheColumn: "max_worker_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "stdevCpu",
		Tooltip:       "StdDev CPU",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "stdev_cpu_time", IsMicroseconds: true},

	// Logical I/O reads
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgReads",
		Tooltip:       "Avg Logical Reads",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_logical_io_reads", CacheColumn: "total_logical_reads", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Logical Reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastReads",
		Tooltip:   "Last Logical Reads",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_logical_io_reads", CacheColumn: "last_logical_reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minReads",
		Tooltip:   "Min Logical Reads",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_logical_io_reads", CacheColumn: "min_logical_reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxReads",
		Tooltip:   "Max Logical Reads",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_logical_io_reads", CacheColumn: "max_logical_reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevReads",
		Tooltip:   "StdDev Logical Reads",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_logical_io_reads"},

	// Logical I/O writes
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgWrites",
		Tooltip:       "Avg Logical Writes",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_logical_io_writes", CacheColumn: "total_logical_writes", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Logical Writes"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastWrites",
		Tooltip:   "Last Logical Writes",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_logical_io_writes", CacheColumn: "last_logical_writes"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minWrites",
		Tooltip:   "Min Logical Writes",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_logical_io_writes", CacheColumn: "min_logical_writes"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxWrites",
		Tooltip:   "Max Logical Writes",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_logical_io_writes", CacheColumn: "max_logical_writes"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevWrites",
		Tooltip:   "StdDev Logical Writes",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_logical_io_writes"},

	// Physical I/O reads
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgPhysReads",
		Tooltip:       "Avg Physical Reads",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_physical_io_reads", CacheColumn: "total_physical_reads", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Physical Reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastPhysReads",
		Tooltip:   "Last Physical Reads",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_physical_io_reads", CacheColumn: "last_physical_reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minPhysReads",
		Tooltip:   "Min Physical Reads",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_physical_io_reads", CacheColumn: "min_physical_reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxPhysReads",
		Tooltip:   "Max Physical Reads",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_physical_io_reads", CacheColumn: "max_physical_reads"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevPhysReads",
		Tooltip:   "StdDev Physical Reads",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_physical_io_reads"},

	// CLR time (microseconds -> milliseconds)
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgClr",
		Tooltip:       "Avg CLR Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_clr_time", CacheColumn: "total_clr_time", IsMicroseconds: true, NeedsAvg: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "lastClr",
		Tooltip:       "Last CLR Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "last_clr_time", CacheColumn: "last_clr_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "minClr",
		Tooltip:       "Min CLR Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMin,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "min_clr_time", CacheColumn: "min_clr_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "maxClr",
		Tooltip:       "Max CLR Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "max_clr_time", CacheColumn: "max_clr_time", IsMicroseconds: true},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "stdevClr",
		Tooltip:       "StdDev CLR Time",
		Type:          funcapi.FieldTypeDuration,
		Units:         "milliseconds",
		DecimalPoints: 2,
		Visible:       false,
		Transform:     funcapi.FieldTransformDuration,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMax,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "stdev_clr_time", IsMicroseconds: true},

	// DOP (degree of parallelism)
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgDop",
		Tooltip:       "Avg DOP",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 1,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_dop", CacheColumn: "total_dop", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Parallelism"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastDop",
		Tooltip:   "Last DOP",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_dop", CacheColumn: "last_dop"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minDop",
		Tooltip:   "Min DOP",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_dop", CacheColumn: "min_dop"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxDop",
		Tooltip:   "Max DOP",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_dop", CacheColumn: "max_dop"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevDop",
		Tooltip:   "StdDev DOP",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_dop"},

	// Memory grant (8KB pages)
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgMemory",
		Tooltip:       "Avg Memory (8KB pages)",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_query_max_used_memory", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Memory Grant"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastMemory",
		Tooltip:   "Last Memory (8KB pages)",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_query_max_used_memory"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minMemory",
		Tooltip:   "Min Memory (8KB pages)",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_query_max_used_memory"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxMemory",
		Tooltip:   "Max Memory (8KB pages)",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_query_max_used_memory"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevMemory",
		Tooltip:   "StdDev Memory",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_query_max_used_memory"},

	// Row count
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgRows",
		Tooltip:       "Avg Rows",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_rowcount", CacheColumn: "total_rows", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Row Count"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastRows",
		Tooltip:   "Last Rows",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_rowcount", CacheColumn: "last_rows"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minRows",
		Tooltip:   "Min Rows",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_rowcount", CacheColumn: "min_rows"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxRows",
		Tooltip:   "Max Rows",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_rowcount", CacheColumn: "max_rows"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevRows",
		Tooltip:   "StdDev Rows",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_rowcount"},

	// SQL Server 2017+ log bytes
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgLogBytes",
		Tooltip:       "Avg Log Bytes",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_log_bytes_used", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average Log Bytes"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastLogBytes",
		Tooltip:   "Last Log Bytes",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_log_bytes_used"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minLogBytes",
		Tooltip:   "Min Log Bytes",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_log_bytes_used"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxLogBytes",
		Tooltip:   "Max Log Bytes",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_log_bytes_used"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevLogBytes",
		Tooltip:   "StdDev Log Bytes",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_log_bytes_used"},

	// SQL Server 2017+ tempdb space
	{ColumnMeta: funcapi.ColumnMeta{
		Name:          "avgTempdb",
		Tooltip:       "Avg TempDB (8KB pages)",
		Type:          funcapi.FieldTypeFloat,
		DecimalPoints: 0,
		Visible:       true,
		Transform:     funcapi.FieldTransformNumber,
		Sort:          funcapi.FieldSortDescending,
		Summary:       funcapi.FieldSummaryMean,
		Filter:        funcapi.FieldFilterRange,
	}, DBColumn: "avg_tempdb_space_used", NeedsAvg: true, sortOpt: true, sortLbl: "Top queries by Average TempDB Usage"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "lastTempdb",
		Tooltip:   "Last TempDB (8KB pages)",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "last_tempdb_space_used"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "minTempdb",
		Tooltip:   "Min TempDB (8KB pages)",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMin,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "min_tempdb_space_used"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "maxTempdb",
		Tooltip:   "Max TempDB (8KB pages)",
		Type:      funcapi.FieldTypeInteger,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "max_tempdb_space_used"},
	{ColumnMeta: funcapi.ColumnMeta{
		Name:      "stdevTempdb",
		Tooltip:   "StdDev TempDB",
		Type:      funcapi.FieldTypeFloat,
		Visible:   false,
		Transform: funcapi.FieldTransformNumber,
		Sort:      funcapi.FieldSortDescending,
		Summary:   funcapi.FieldSummaryMax,
		Filter:    funcapi.FieldFilterRange,
	}, DBColumn: "stdev_tempdb_space_used"},
}

// funcapi.SortableColumn interface implementation for queryColumn.
func (c queryColumn) IsSortOption() bool  { return c.sortOpt }
func (c queryColumn) SortLabel() string   { return c.sortLbl }
func (c queryColumn) IsDefaultSort() bool { return c.defaultSort }
func (c queryColumn) ColumnName() string  { return c.Name }
func (c queryColumn) SortColumn() string  { return "" }

type queryChartGroup struct {
	key          string
	title        string
	columns      []string
	defaultChart bool
}

var queryChartGroups = []queryChartGroup{
	{key: "Calls", title: "Number of Calls", columns: []string{"calls"}, defaultChart: true},
	{key: "Time", title: "Execution Time", columns: []string{"totalTime", "avgTime", "lastTime", "minTime", "maxTime", "stdevTime"}, defaultChart: true},
	{key: "CPU", title: "CPU Time", columns: []string{"totalCpu", "avgCpu", "lastCpu", "minCpu", "maxCpu", "stdevCpu"}},
	{key: "LogicalIO", title: "Logical I/O", columns: []string{"totalReads", "avgReads", "lastReads", "minReads", "maxReads", "stdevReads", "avgWrites", "lastWrites", "minWrites", "maxWrites", "stdevWrites"}},
	{key: "PhysicalIO", title: "Physical Reads", columns: []string{"avgPhysReads", "lastPhysReads", "minPhysReads", "maxPhysReads", "stdevPhysReads"}},
	{key: "Waits", title: "Wait Time", columns: []string{"totalWait", "totalLockWait"}},
	{key: "CLR", title: "CLR Time", columns: []string{"avgClr", "lastClr", "minClr", "maxClr", "stdevClr"}},
	{key: "DOP", title: "Parallelism", columns: []string{"avgDop", "lastDop", "minDop", "maxDop", "stdevDop"}},
	{key: "Memory", title: "Memory Grant", columns: []string{"avgMemory", "lastMemory", "minMemory", "maxMemory", "stdevMemory"}},
	{key: "Rows", title: "Rows", columns: []string{"avgRows", "lastRows", "minRows", "maxRows", "stdevRows"}},
	{key: "LogBytes", title: "Log Bytes", columns: []string{"avgLogBytes", "lastLogBytes", "minLogBytes", "maxLogBytes", "stdevLogBytes"}},
	{key: "TempDB", title: "TempDB Usage", columns: []string{"avgTempdb", "lastTempdb", "minTempdb", "maxTempdb", "stdevTempdb"}},
}

// availableQueryColumns returns the columns of table that source backs on this server.
func availableQueryColumns(table []queryColumn, source statsSource, available map[string]bool) []queryColumn {
	var cols []queryColumn
	for _, col := range table {
		dbColumn := col.DBColumn
		if source == statsSourcePlanCache {
			dbColumn = col.CacheColumn
		}
		if col.IsIdentity || available[dbColumn] {
			cols = append(cols, col)
		}
	}
	return cols
}

// resolveSortColumn returns sortKey when cols offer it for sorting, otherwise the first sort option.
func resolveSortColumn(sortKey string, cols []queryColumn) string {
	for _, col := range cols {
		if col.Name == sortKey && col.IsSortOption() {
			return col.Name
		}
	}

	for _, col := range cols {
		if col.IsSortOption() {
			return col.Name
		}
	}

	for _, col := range cols {
		if !col.IsIdentity {
			return col.Name
		}
	}

	if len(cols) > 0 {
		return cols[0].Name
	}

	return ""
}

func defaultSortColumn(sortParam funcapi.ParamConfig) string {
	for _, option := range sortParam.Options {
		if option.Default {
			return option.ID
		}
	}
	if len(sortParam.Options) > 0 {
		return sortParam.Options[0].ID
	}
	return ""
}

// decorateQueryColumns adds the grouping and charting options.
func decorateQueryColumns(cols []queryColumn) []queryColumn {
	out := make([]queryColumn, len(cols))
	index := make(map[string]int, len(cols))
	for i, col := range cols {
		out[i] = col
		index[col.Name] = i
	}

	if idx, ok := index["database"]; ok {
		out[idx].GroupBy = &funcapi.GroupByOptions{
			IsDefault: true,
		}
	}

	for _, group := range queryChartGroups {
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

func queryColumnSet(cols []queryColumn) funcapi.ColumnSet[queryColumn] {
	return funcapi.Columns(cols, func(c queryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

// lastValueExpression selects every last_* value from one execution while aggregating all matching history.
func lastValueExpression(col queryColumn, alias, dbColumn string) string {
	expr := fmt.Sprintf("MAX(CASE WHEN %s.execution_rank = 1 THEN %s.%s END)", alias, alias, dbColumn)
	if col.IsMicroseconds {
		expr += " / 1000.0"
	}
	return fmt.Sprintf("%s AS [%s]", expr, col.Name)
}

type queryRowScanner interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

func scanQueryRows(rows queryRowScanner, cols []queryColumn) ([][]any, error) {
	specs := make([]sqlquery.ScanColumnSpec, len(cols))
	for i, col := range cols {
		specs[i] = queryColumnScanSpec(col)
	}

	data, err := sqlquery.ScanTypedRows(rows, specs)
	if err != nil {
		return nil, fmt.Errorf("row scan failed: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration error: %w", err)
	}
	return data, nil
}

func queryColumnScanSpec(col queryColumn) sqlquery.ScanColumnSpec {
	spec := sqlquery.ScanColumnSpec{}
	switch col.Type {
	case funcapi.FieldTypeString:
		spec.Type = sqlquery.ScanValueString
		if col.Name == "query" {
			spec.Transform = func(v any) any {
				s, _ := v.(string)
				return strmutil.TruncateText(s, maxQueryTextLength)
			}
		}
	case funcapi.FieldTypeInteger, funcapi.FieldTypeTimestamp:
		spec.Type = sqlquery.ScanValueInteger
	case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		spec.Type = sqlquery.ScanValueFloat
	default:
		spec.Type = sqlquery.ScanValueDiscard
	}
	return spec
}
