// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"errors"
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

const topQueriesHelp = "Top SQL queries from pg_stat_statements. " +
	"WARNING: Query text may contain unmasked literals (potential PII)."

// statementsView is the view that topQueriesSQL reads, in its default schema.
const statementsView = "pg_catalog.pg_stat_statements"

// statementsViewSQL finds the schema of the pg_stat_statements view and its column with the total time. The view must
// belong to the extension, because another user can create one with that name.
const statementsViewSQL = `
SELECT n.nspname, a.attname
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

var errNoStatementStatistics = errors.New("the pg_stat_statements extension is not installed in this database " +
	"(run 'CREATE EXTENSION pg_stat_statements')")

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(topQueriesColumns)},
	}
}

func newFuncTopQueries(db *lazyDB, cfg QueryConfig, timeout time.Duration) *queryTable {
	return &queryTable{
		db:       db,
		function: topQueriesFunctionConfig(),
		columns:  topQueriesColumns,
		sql:      topQueriesSQL,
		adaptSQL: adaptTopQueriesSQL,
		disabled: cfg.Disabled,
		timeout:  cfg.timeoutOr(timeout),
		limit:    cfg.rowLimit(),
	}
}

// adaptTopQueriesSQL makes the query fit the server. The view can be in another schema than pg_catalog. PostgreSQL 13
// renamed the time columns, such as total_time to total_exec_time. YugabyteDB versions that are based on PostgreSQL 11
// have the old names.
func adaptTopQueriesSQL(ctx context.Context, db *sql.DB, query string) (string, error) {
	var schema, column string
	err := db.QueryRowContext(ctx, statementsViewSQL).Scan(&schema, &column)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNoStatementStatistics
	}
	if err != nil {
		return "", err
	}
	query = strings.Replace(query, statementsView, pgx.Identifier{schema, "pg_stat_statements"}.Sanitize(), 1)
	if column == "total_time" {
		query = strings.ReplaceAll(query, "_exec_time", "_time")
	}
	return query, nil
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
		sortLbl: "Top queries by Calls",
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
		sortLbl:     "Top queries by Total Time",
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
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "s.mean_exec_time",
		sortOpt: true,
		sortLbl: "Top queries by Mean Time",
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
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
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
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "s.max_exec_time",
		sortOpt: true,
		sortLbl: "Top queries by Max Time",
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
		sortLbl: "Top queries by Rows Returned",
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
			Chart: &funcapi.ChartOptions{
				Group: "Time",
				Title: "Execution Time",
			},
		},
		sqlExpr: "s.stddev_exec_time",
	},
}
