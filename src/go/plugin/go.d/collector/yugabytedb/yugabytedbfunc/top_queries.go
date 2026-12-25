// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const topQueriesMethodID = "top-queries"

// The queries name every function, operator, type and relation with its schema. Without it, the search_path decides what
// a name means, and the owner of the database could run their own code with the rights of the monitoring user.
const topQueriesSQL = `
SELECT %s
FROM pg_catalog.pg_stat_statements s
JOIN pg_catalog.pg_database d ON d.oid OPERATOR(pg_catalog.=) s.dbid
JOIN pg_catalog.pg_user u ON u.usesysid OPERATOR(pg_catalog.=) s.userid
ORDER BY %s DESC NULLS LAST
LIMIT $1`

// statementsView is the view that topQueriesSQL reads, in its default schema.
const statementsView = "pg_catalog.pg_stat_statements"

// statementsViewSQL finds the schema of the pg_stat_statements view, its column with the total time, and whether the
// server has the view with the time of the last reset. The first view must belong to the extension, because another user
// can create one with that name. The second one counts only in pg_catalog, where other users cannot create a view.
const statementsViewSQL = `
SELECT n.nspname, a.attname, pg_catalog.to_regclass('pg_catalog.pg_stat_statements_info'::pg_catalog.text) IS NOT NULL
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_depend d ON d.refobjid OPERATOR(pg_catalog.=) e.oid
JOIN pg_catalog.pg_class c ON c.oid OPERATOR(pg_catalog.=) d.objid
JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) c.relnamespace
JOIN pg_catalog.pg_attribute a ON a.attrelid OPERATOR(pg_catalog.=) c.oid
WHERE e.extname OPERATOR(pg_catalog.=) 'pg_stat_statements'
  AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_extension'::pg_catalog.regclass
  AND d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
  AND d.deptype OPERATOR(pg_catalog.=) 'e'
  AND c.relname OPERATOR(pg_catalog.=) 'pg_stat_statements'
  AND a.attname OPERATOR(pg_catalog.=) ANY (ARRAY['total_exec_time', 'total_time']::pg_catalog.name[])`

const lastResetSQL = `SELECT stats_reset FROM pg_catalog.pg_stat_statements_info`

var errNoStatementStatistics = errors.New("the pg_stat_statements extension is not installed in this database " +
	"(run 'CREATE EXTENSION pg_stat_statements')")

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp(time.Time{}),
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{topQueriesSortParam(time.Time{})},
	}
}

// topQueriesHelp describes the table with the time of the last reset, or without it when it is zero.
func topQueriesHelp(lastReset time.Time) string {
	since := "since the statistics were last reset"
	if !lastReset.IsZero() {
		since = fmt.Sprintf("since %s UTC, when the statistics were last reset",
			lastReset.UTC().Format("2006-01-02 15:04"))
	}
	return "The statements that cost the most on this node " + since + ", from pg_stat_statements. " +
		"The time picker does not change this period. " +
		"WARNING: Query text may contain unmasked literals (potential PII)."
}

// topQueriesSortParam returns the sort options, each with the period that the numbers cover.
func topQueriesSortParam(lastReset time.Time) funcapi.ParamConfig {
	period := "since last reset"
	if !lastReset.IsZero() {
		period = "since " + lastReset.UTC().Format(time.DateOnly)
	}
	param := funcapi.BuildSortParam(topQueriesColumns)
	for i := range param.Options {
		param.Options[i].Name += ", " + period
	}
	return param
}

func newFuncTopQueries(db *lazyDB, cfg QueryConfig, timeout time.Duration) *queryTable {
	return &queryTable{
		db:       db,
		function: topQueriesFunctionConfig(),
		columns:  topQueriesColumns,
		sql:      topQueriesSQL,
		adapt:    adaptTopQueries,
		disabled: cfg.Disabled,
		timeout:  cfg.timeoutOr(timeout),
		limit:    cfg.rowLimit(),
	}
}

// adaptTopQueries makes the table fit the server. The view can be in another schema than pg_catalog. PostgreSQL 13
// renamed the time columns, such as total_time to total_exec_time, and PostgreSQL 14 added the time of the last reset.
// YugabyteDB versions that are based on PostgreSQL 11 have the old names and no such time.
func adaptTopQueries(ctx context.Context, db *sql.DB, view tableView) (tableView, error) {
	var schema, column string
	var hasInfo bool
	err := db.QueryRowContext(ctx, statementsViewSQL).Scan(&schema, &column, &hasInfo)
	if errors.Is(err, sql.ErrNoRows) {
		return tableView{}, errNoStatementStatistics
	}
	if err != nil {
		return tableView{}, err
	}
	if column == "total_time" {
		view.query = strings.ReplaceAll(view.query, "_exec_time", "_time")
	}
	view.query = strings.Replace(view.query, statementsView, pgx.Identifier{schema, "pg_stat_statements"}.Sanitize(), 1)
	if hasInfo {
		view.describe = describeLastReset
	}
	return view, nil
}

// describeLastReset names the time of the last reset. Without it, the declared texts still say what the numbers cover.
func describeLastReset(ctx context.Context, db *sql.DB, view tableView) tableView {
	var lastReset time.Time
	if err := db.QueryRowContext(ctx, lastResetSQL).Scan(&lastReset); err != nil {
		return view
	}
	view.help = topQueriesHelp(lastReset)
	view.params = []funcapi.ParamConfig{topQueriesSortParam(lastReset)}
	return view
}

var topQueriesColumns = []queryColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "queryId",
			Tooltip:   "Query ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			UniqueKey: true,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		sqlExpr: "s.queryid::pg_catalog.text",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "query",
			Tooltip:   "Query",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  false,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformSQL,
			Sticky:    true,
			FullWidth: true,
			Wrap:      true,
		},
		sqlExpr: "s.query",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "database",
			Tooltip:   "Database",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy: &funcapi.GroupByOptions{
				IsDefault: true,
			},
		},
		sqlExpr: "d.datname",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "user",
			Tooltip:   "User",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy:   &funcapi.GroupByOptions{},
		},
		sqlExpr: "u.usename",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "calls",
			Tooltip:   "Calls",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group:     "Calls",
				Title:     "Number of Calls",
				IsDefault: true,
			},
		},
		sqlExpr: "s.calls",
		sortOpt: true,
		sortLbl: "Calls",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "totalTime",
			Tooltip:       "Total Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group:     "Time",
				Title:     "Execution Time",
				IsDefault: true,
			},
		},
		sqlExpr:     "s.total_exec_time",
		sortOpt:     true,
		defaultSort: true,
		sortLbl:     "Total Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "meanTime",
			Tooltip:       "Mean Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMean,
		},
		sqlExpr: "s.mean_exec_time",
		sortOpt: true,
		sortLbl: "Mean Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "minTime",
			Tooltip:       "Min Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMin,
		},
		sqlExpr: "s.min_exec_time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "maxTime",
			Tooltip:       "Max Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		sqlExpr: "s.max_exec_time",
		sortOpt: true,
		sortLbl: "Max Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rows",
			Tooltip:   "Rows",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "Rows",
				Title: "Rows",
			},
		},
		sqlExpr: "s.rows",
		sortOpt: true,
		sortLbl: "Rows Returned",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "stddevTime",
			Tooltip:       "Stddev Time",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       false,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		sqlExpr: "s.stddev_exec_time",
	},
}
