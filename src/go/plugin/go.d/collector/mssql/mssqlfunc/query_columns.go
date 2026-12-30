// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

const (
	// queryStoreWaitColumn is the column of sys.query_store_wait_stats that the wait columns need.
	queryStoreWaitColumn = "total_query_wait_time_ms"
)

// queryColumn is a column of Top Queries or Query History. Its Name is the header in the dashboard.
type queryColumn struct {
	funcapi.ColumnMeta
	id           string // alias in SQL and ID of the sort choice; a Function call cannot carry a name with a space
	storeColumn  string // in sys.query_store_runtime_stats
	cacheColumn  string // in sys.dm_exec_query_stats; empty when the plan cache has no equivalent
	aggregate    queryAggregate
	microseconds bool   // in SQL Server, while the dashboard gets milliseconds
	expression   string // SQL over the rows of Query Store, instead of the one that aggregate implies
	identity     bool   // tells which query it is, and does not depend on the version of the server
	sortChoice   bool
}

// queryAggregate is how a column combines the executions of a query.
type queryAggregate int

const (
	aggregateNone queryAggregate = iota
	aggregateTotal
	aggregateAverage
	aggregateLast
	aggregateMin
	aggregateMax
	aggregateDeviation
)

// funcapi.SortableColumn implementation. The first choice is the default.
func (c queryColumn) IsSortOption() bool  { return c.sortChoice }
func (c queryColumn) SortLabel() string   { return c.Name }
func (c queryColumn) IsDefaultSort() bool { return c.id == queryColumnTotalTime }
func (c queryColumn) ColumnName() string  { return c.id }
func (c queryColumn) SortColumn() string  { return c.Name }

const (
	queryColumnHash      = "queryHash"
	queryColumnText      = "query"
	queryColumnTotalTime = "totalTime"
	queryColumnLockWait  = "totalLockWait"
	queryColumnDatabase  = "database"
)

// queryColumns are the columns of Top Queries, in display order. Query History has them too.
//
// A response has the columns that the server knows, so the versions of SQL Server need no comparison. The plan cache has
// no deviations and no waits. Its memory columns measure something else, in other units, than those of Query Store.
var queryColumns = slices.Concat(
	[]queryColumn{
		{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      "Query Hash",
				Tooltip:   "Query Hash",
				Type:      funcapi.FieldTypeString,
				Transform: funcapi.FieldTransformNone,
				Sort:      funcapi.FieldSortAscending,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterMultiselect,
			},
			id:         queryColumnHash,
			expression: "CONVERT(VARCHAR(64), rs.query_hash, 1)",
			identity:   true,
		},
		{
			ColumnMeta: funcapi.ColumnMeta{
				Name: "Query",
				Tooltip: "Text of the query without its parameter list. Rows with the same text can differ in the types of " +
					"their parameters. Query Plan shows the text with the list.",
				Type:      funcapi.FieldTypeString,
				Visible:   true,
				Transform: funcapi.FieldTransformSQL,
				Sort:      funcapi.FieldSortAscending,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterMultiselect,
				Sticky:    true,
				FullWidth: true,
			},
			id:       queryColumnText,
			identity: true,
		},
		totalTimeColumn(queryColumnTotalTime, "Total Time", "Total Time").of("avg_duration", "total_elapsed_time"),
		totalTimeColumn("totalCpu", "Total CPU", "Total CPU Time").of("avg_cpu_time", "total_worker_time"),
		totalTimeColumn(
			queryColumnLockWait,
			"Lock Wait",
			"Time spent waiting for locks. Every thread of a parallel query counts, so this can exceed the total time.",
		).ofWaits("rs.lock_wait_ms"),
		totalCountColumn("totalReads", "Total Reads", "Total Logical Reads").
			of("avg_logical_io_reads", "total_logical_reads").
			as("CONVERT(BIGINT, ROUND(SUM(rs.avg_logical_io_reads * rs.count_executions), 0))"),
		totalCountColumn("calls", "Calls", "Calls").
			of("count_executions", "execution_count").
			as("SUM(rs.count_executions)"),
		{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      "Database",
				Tooltip:   "Database",
				Type:      funcapi.FieldTypeString,
				Visible:   true,
				Transform: funcapi.FieldTransformNone,
				Sort:      funcapi.FieldSortAscending,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterMultiselect,
				GroupBy: &funcapi.GroupByOptions{
					IsDefault: true,
				},
			},
			id:       queryColumnDatabase,
			identity: true,
		},
	},
	queryMeasurement{
		id:       "Time",
		name:     "Time",
		tooltip:  "Time",
		store:    "duration",
		cache:    "elapsed_time",
		duration: true,
	}.columns(),
	queryMeasurement{
		id:       "Cpu",
		name:     "CPU",
		tooltip:  "CPU",
		store:    "cpu_time",
		cache:    "worker_time",
		duration: true,
	}.columns(),
	queryMeasurement{
		id:      "Reads",
		name:    "Reads",
		tooltip: "Logical Reads",
		store:   "logical_io_reads",
		cache:   "logical_reads",
	}.columns(),
	queryMeasurement{
		id:      "Writes",
		name:    "Writes",
		tooltip: "Logical Writes",
		store:   "logical_io_writes",
		cache:   "logical_writes",
	}.columns(),
	queryMeasurement{
		id:      "PhysReads",
		name:    "Physical Reads",
		tooltip: "Physical Reads",
		store:   "physical_io_reads",
		cache:   "physical_reads",
	}.columns(),
	queryMeasurement{
		id:       "Clr",
		name:     "CLR Time",
		tooltip:  "CLR Time",
		store:    "clr_time",
		cache:    "clr_time",
		duration: true,
		hidden:   true,
	}.columns(),
	queryMeasurement{
		id:       "Dop",
		name:     "DOP",
		tooltip:  "DOP",
		store:    "dop",
		cache:    "dop",
		decimals: 1,
	}.columns(),
	queryMeasurement{
		id:      "Memory",
		name:    "Memory",
		tooltip: "Memory (8KB pages)",
		store:   "query_max_used_memory",
	}.columns(),
	queryMeasurement{
		id:      "Rows",
		name:    "Rows",
		tooltip: "Rows",
		store:   "rowcount",
		cache:   "rows",
	}.columns(),
	queryMeasurement{
		id:      "LogBytes",
		name:    "Log Bytes",
		tooltip: "Log Bytes",
		store:   "log_bytes_used",
	}.columns(),
	queryMeasurement{
		id:      "Tempdb",
		name:    "TempDB",
		tooltip: "TempDB (8KB pages)",
		store:   "tempdb_space_used",
	}.columns(),
)

// totalTimeColumn adds up a time over all executions. Each total is a chart of its own, because the dashboard stacks the
// columns of a chart in one bar, and a total on top of an average means nothing.
func totalTimeColumn(id, name, tooltip string) queryColumn {
	return queryColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          name,
			Tooltip:       tooltip,
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       true,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummarySum,
			Filter:        funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group:     name,
				Title:     name,
				IsDefault: id == queryColumnTotalTime,
			},
		},
		id:           id,
		aggregate:    aggregateTotal,
		microseconds: true,
		sortChoice:   true,
	}
}

func totalCountColumn(id, name, tooltip string) queryColumn {
	return queryColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      name,
			Tooltip:   tooltip,
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Filter:    funcapi.FieldFilterRange,
			Chart: &funcapi.ChartOptions{
				Group:     name,
				Title:     name,
				IsDefault: id == "calls",
			},
		},
		id:         id,
		aggregate:  aggregateTotal,
		sortChoice: true,
	}
}

func (c queryColumn) of(storeColumn, cacheColumn string) queryColumn {
	c.storeColumn, c.cacheColumn = storeColumn, cacheColumn
	return c
}

func (c queryColumn) as(expression string) queryColumn {
	c.expression = expression
	return c
}

// ofWaits adds up a wait column. Query Store records only waits that happened, so no row means zero or that nothing was
// captured. It is zero when some query has a wait in every interval of the row, else NULL.
func (c queryColumn) ofWaits(column string) queryColumn {
	return c.of(queryStoreWaitColumn, "").as(fmt.Sprintf(
		"CASE WHEN SUM(%[1]s) > 0 OR COUNT(rs.wait_interval_id) = COUNT(*) THEN COALESCE(SUM(%[1]s), 0) END",
		column,
	))
}

// queryMeasurement is a value that SQL Server records for every execution. It gives a column for the average, which is
// shown, and hidden ones for the last, lowest and highest value and the deviation.
type queryMeasurement struct {
	id, name, tooltip string // the ends of the IDs, names and tooltips: "Cpu" gives "avgCpu"
	store, cache      string // the ends of the columns of SQL Server: "cpu_time" gives "avg_cpu_time"
	duration          bool
	decimals          int
	hidden            bool // also the average
}

func (m queryMeasurement) columns() []queryColumn {
	// The averages of Query Store have to be weighted, while the plan cache has totals to divide.
	column := func(
		prefix, cachePrefix, name string,
		aggregate queryAggregate,
		summary funcapi.FieldSummary,
	) queryColumn {
		col := queryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      name + " " + m.name,
				Tooltip:   name + " " + m.tooltip,
				Type:      funcapi.FieldTypeInteger,
				Transform: funcapi.FieldTransformNumber,
				Sort:      funcapi.FieldSortDescending,
				Summary:   summary,
				Filter:    funcapi.FieldFilterRange,
			},
			id:           prefix + m.id,
			storeColumn:  prefix + "_" + m.store,
			aggregate:    aggregate,
			microseconds: m.duration,
		}
		if m.cache != "" && cachePrefix != "" {
			col.cacheColumn = cachePrefix + "_" + m.cache
		}
		switch {
		case m.duration:
			col.Type = funcapi.FieldTypeDuration
			col.Units = "milliseconds"
			col.DecimalPoints = 2
			col.Transform = funcapi.FieldTransformDuration
		case aggregate == aggregateAverage:
			col.Type = funcapi.FieldTypeFloat
			col.DecimalPoints = m.decimals
		case aggregate == aggregateDeviation:
			col.Type = funcapi.FieldTypeFloat
		}
		return col
	}
	average := column("avg", "total", "Avg", aggregateAverage, funcapi.FieldSummaryMean)
	average.Visible = !m.hidden
	average.sortChoice = !m.hidden
	return []queryColumn{
		average,
		column("last", "last", "Last", aggregateLast, funcapi.FieldSummaryMax),
		column("min", "min", "Min", aggregateMin, funcapi.FieldSummaryMin),
		column("max", "max", "Max", aggregateMax, funcapi.FieldSummaryMax),
		column("stdev", "", "StdDev", aggregateDeviation, funcapi.FieldSummaryMax),
	}
}

func queryColumnIndex(cols []queryColumn, id string) int {
	return slices.IndexFunc(cols, func(c queryColumn) bool { return c.id == id })
}

// valueExpression is SQL for a column that takes the value of one execution. Rows of the last execution have the
// execution_rank 1.
func (c queryColumn) valueExpression(alias, column string) string {
	switch c.aggregate {
	case aggregateLast:
		return c.inMilliseconds(
			fmt.Sprintf("MAX(CASE WHEN %[1]s.execution_rank = 1 THEN %[1]s.%[2]s END)", alias, column),
		)
	case aggregateMin:
		return c.inMilliseconds(fmt.Sprintf("MIN(%s.%s)", alias, column))
	default:
		return c.inMilliseconds(fmt.Sprintf("MAX(%s.%s)", alias, column))
	}
}

func (c queryColumn) inMilliseconds(expression string) string {
	if c.microseconds {
		return expression + " / 1000.0"
	}
	return expression
}

// scanSpec tells how to read the column. A missing value stays empty, because zero would be a claim.
func (c queryColumn) scanSpec() sqlquery.ScanColumnSpec {
	spec := sqlquery.ScanColumnSpec{
		KeepNull: true,
	}
	switch c.Type {
	case funcapi.FieldTypeString:
		spec.Type = sqlquery.ScanValueString
		if c.id == queryColumnText {
			spec.Transform = func(v any) any {
				s, _ := v.(string)
				return tableQueryText(s)
			}
		}
	case funcapi.FieldTypeInteger, funcapi.FieldTypeTimestamp:
		spec.Type = sqlquery.ScanValueInteger
	default:
		spec.Type = sqlquery.ScanValueFloat
	}
	return spec
}
