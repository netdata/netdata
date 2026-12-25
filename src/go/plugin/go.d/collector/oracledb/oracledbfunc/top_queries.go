// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"context"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	topQueriesMethodID = "top-queries"
	topQueriesHelp     = "The statements that cost the most, from V$SQLSTATS. Each row counts since Oracle loaded the " +
		"statement into memory, so the start differs. The time picker does not change this."
)

// topQueriesSQL has verbs for the select list, the join of the schema name, the sort column and the row limit.
const topQueriesSQL = `
SELECT %s
FROM v$sqlstats s
%s
WHERE NVL(s.executions, 0) > 0
ORDER BY %s DESC NULLS LAST
FETCH FIRST %d ROWS ONLY
`

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp + queryTextWarning,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(topQueriesColumns)},
	}
}

var topQueriesColumns = []queryColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "sqlId",
			Tooltip:   "SQL ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			UniqueKey: true,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.sql_id",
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
		selectExpr: "s.sql_text",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "schema",
			Tooltip:   "Schema",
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
		selectExpr: "s.parsing_schema_name",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "executions",
			Tooltip:   "Executions",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group:     "Calls",
				Title:     "Executions",
				IsDefault: true,
			},
		},
		selectExpr: "NVL(s.executions, 0)",
		sortOption: true,
		sortLabel:  "Executions, since loaded",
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
		selectExpr:  "NVL(s.elapsed_time, 0) / 1000",
		sortOption:  true,
		defaultSort: true,
		sortLabel:   "Total Time, since loaded",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "avgTime",
			Tooltip:       "Avg Time",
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
		selectExpr: "CASE WHEN NVL(s.executions,0) = 0 THEN 0 ELSE (s.elapsed_time / s.executions) / 1000 END",
		sortOption: true,
		sortLabel:  "Avg Time, since loaded",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "cpuTime",
			Tooltip:       "CPU Time",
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
				Group: "CPU",
				Title: "CPU Time",
			},
		},
		selectExpr: "NVL(s.cpu_time, 0) / 1000",
		sortOption: true,
		sortLabel:  "CPU Time, since loaded",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "bufferGets",
			Tooltip:   "Buffer Gets",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "IO",
				Title: "I/O",
			},
		},
		selectExpr: "NVL(s.buffer_gets, 0)",
		sortOption: true,
		sortLabel:  "Buffer Gets, since loaded",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "diskReads",
			Tooltip:   "Disk Reads",
			Type:      funcapi.FieldTypeInteger,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "IO",
				Title: "I/O",
			},
		},
		selectExpr: "NVL(s.disk_reads, 0)",
		sortOption: true,
		sortLabel:  "Disk Reads, since loaded",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "rowsProcessed",
			Tooltip:   "Rows Processed",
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
		selectExpr: "NVL(s.rows_processed, 0)",
		sortOption: true,
		sortLabel:  "Rows Processed, since loaded",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "parseCalls",
			Tooltip:   "Parse Calls",
			Type:      funcapi.FieldTypeInteger,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformNumber,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummarySum,
			Chart: &funcapi.ChartOptions{
				Group: "Parse",
				Title: "Parse Calls",
			},
		},
		selectExpr: "NVL(s.parse_calls, 0)",
		sortOption: true,
		sortLabel:  "Parse Calls, since loaded",
	},

	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "module",
			Tooltip:   "Module",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy:   &funcapi.GroupByOptions{},
		},
		selectExpr:     "s.module",
		requiresColumn: "MODULE",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "action",
			Tooltip:   "Action",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			GroupBy:   &funcapi.GroupByOptions{},
		},
		selectExpr:     "s.action",
		requiresColumn: "ACTION",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "lastActiveTime",
			Tooltip:   "Last Active",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  false,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformText,
		},
		selectExpr:     "TO_CHAR(CAST(s.last_active_time AS TIMESTAMP), 'YYYY-MM-DD\"T\"HH24:MI:SS.FF3')",
		requiresColumn: "LAST_ACTIVE_TIME",
	},
}

// topQueriesLayout is the table that the v$sqlstats columns of the server support.
type topQueriesLayout struct {
	cols []queryColumn
	join string // the join that resolves the schema name, if needed
}

// funcTopQueries handles the top-queries function.
type funcTopQueries struct {
	db  Deps
	cfg QueryConfig
}

func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	if f.cfg.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	queryCtx, cancel := context.WithTimeout(ctx, f.cfg.Timeout.Duration())
	defer cancel()
	cols := f.layout(queryCtx).cols
	return []funcapi.ParamConfig{funcapi.BuildSortParam(cols)}, nil
}

func (f *funcTopQueries) Cleanup(context.Context) {}

func (f *funcTopQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	if f.cfg.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	queryCtx, cancel := context.WithTimeout(ctx, f.cfg.Timeout.Duration())
	defer cancel()

	layout := f.layout(queryCtx)
	sortColumn := resolveSortColumn(layout.cols, params.Column("__sort"))
	if sortColumn == "" {
		return funcapi.InternalErrorResponse("no sortable columns available")
	}

	joinClause := ""
	if layout.join != "" {
		joinClause = "\n" + layout.join
	}
	query := fmt.Sprintf(topQueriesSQL, buildSelectClause(layout.cols), joinClause, sortColumn, f.cfg.Limit)
	rows, err := f.db.QueryContext(queryCtx, query)
	if err != nil {
		return queryErrorResponse(queryCtx, "top queries", err)
	}
	defer rows.Close()

	data, err := scanRows(rows, layout.cols)
	if err != nil {
		return funcapi.InternalErrorResponse("%s", err)
	}
	resp := tableResponse(layout.cols, data, sortColumn, topQueriesHelp, "No SQL statements found.")
	resp.ChartingConfig = columnSet(layout.cols).BuildCharting()
	return resp
}

// layout probes the columns of v$sqlstats. When the probe fails, the table keeps the standard columns only.
func (f *funcTopQueries) layout(ctx context.Context) topQueriesLayout {
	available, err := f.fetchSQLStatsColumns(ctx)
	if err != nil {
		cols := make([]queryColumn, 0, len(topQueriesColumns))
		for _, col := range topQueriesColumns {
			if col.requiresColumn == "" {
				cols = append(cols, col)
			}
		}
		return topQueriesLayout{
			cols: cols,
		}
	}
	return buildLayout(available)
}

func (f *funcTopQueries) fetchSQLStatsColumns(ctx context.Context) (map[string]bool, error) {
	rows, err := f.db.QueryContext(ctx, "SELECT * FROM v$sqlstats WHERE 1=0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}

	cols := make(map[string]bool, len(names))
	for _, name := range names {
		cols[strings.ToUpper(name)] = true
	}

	return cols, nil
}

func buildLayout(available map[string]bool) topQueriesLayout {
	schemaExpr, schemaJoin := resolveSchemaExpr(available)
	filtered := make([]queryColumn, 0, len(topQueriesColumns))
	for _, col := range topQueriesColumns {
		if col.Name == "schema" {
			if schemaExpr == "" {
				continue
			}
			col.selectExpr = schemaExpr
		}
		if col.requiresColumn != "" && !available[strings.ToUpper(col.requiresColumn)] {
			continue
		}
		filtered = append(filtered, col)
	}
	return topQueriesLayout{
		cols: filtered,
		join: schemaJoin,
	}
}

// resolveSchemaExpr returns the select expression of the schema name and the join it needs, from the first
// v$sqlstats column that the server has: PARSING_SCHEMA_NAME, PARSING_SCHEMA_ID or LAST_EXEC_USER_ID.
func resolveSchemaExpr(available map[string]bool) (expr, join string) {
	switch {
	case available["PARSING_SCHEMA_NAME"]:
		return "s.parsing_schema_name", ""
	case available["PARSING_SCHEMA_ID"]:
		return "COALESCE(u.username, TO_CHAR(s.parsing_schema_id))", "LEFT JOIN all_users u ON u.user_id = s.parsing_schema_id"
	case available["LAST_EXEC_USER_ID"]:
		return "COALESCE(u.username, TO_CHAR(s.last_exec_user_id))", "LEFT JOIN all_users u ON u.user_id = s.last_exec_user_id"
	default:
		return "", ""
	}
}
