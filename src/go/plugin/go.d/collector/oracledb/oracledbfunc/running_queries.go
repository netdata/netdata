// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	runningQueriesMethodID = "running-queries"
	runningQueriesHelp     = "Currently running SQL statements from V$SESSION."
)

// runningQueriesSQL has verbs for the select list and the sort column, and one for the row limit.
const runningQueriesSQL = `
SELECT %s
FROM v$session s
LEFT JOIN v$sql q
  ON q.sql_id = s.sql_id AND q.child_number = s.sql_child_number
WHERE s.type = 'USER'
  AND s.status = 'ACTIVE'
  AND s.sql_id IS NOT NULL
ORDER BY %s DESC NULLS LAST
FETCH FIRST %d ROWS ONLY
`

func runningQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             runningQueriesMethodID,
		Name:           "Running Queries",
		UpdateEvery:    10,
		Help:           runningQueriesHelp + queryTextWarning,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)},
	}
}

var runningQueriesColumns = []queryColumn{
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "sessionId",
			Tooltip:   "Session",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  false,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			UniqueKey: true,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.sid || ',' || s.serial#",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "username",
			Tooltip:   "User",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.username",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "status",
			Tooltip:   "Status",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.status",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "type",
			Tooltip:   "Type",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.type",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "sqlId",
			Tooltip:   "SQL ID",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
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
		selectExpr: "q.sql_text",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:          "lastCallMs",
			Tooltip:       "Elapsed",
			Type:          funcapi.FieldTypeDuration,
			Units:         "milliseconds",
			DecimalPoints: 2,
			Visible:       true,
			Sortable:      true,
			Filter:        funcapi.FieldFilterRange,
			Transform:     funcapi.FieldTransformDuration,
			Sort:          funcapi.FieldSortDescending,
			Summary:       funcapi.FieldSummaryMax,
		},
		selectExpr:  "NVL(s.last_call_et, 0) * 1000",
		sortOption:  true,
		defaultSort: true,
		sortLabel:   "Running queries by Elapsed Time",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "sqlExecStart",
			Tooltip:   "SQL Exec Start",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterRange,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMax,
		},
		selectExpr: "TO_CHAR(CAST(s.sql_exec_start AS TIMESTAMP), 'YYYY-MM-DD\"T\"HH24:MI:SS.FF3')",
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
		},
		selectExpr: "s.module",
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
		},
		selectExpr: "s.action",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "program",
			Tooltip:   "Program",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.program",
	},
	{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "machine",
			Tooltip:   "Machine",
			Type:      funcapi.FieldTypeString,
			Visible:   false,
			Sortable:  true,
			Filter:    funcapi.FieldFilterMultiselect,
			Transform: funcapi.FieldTransformText,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
		},
		selectExpr: "s.machine",
	},
}

// funcRunningQueries handles the running-queries function.
type funcRunningQueries struct {
	db  Deps
	cfg QueryConfig
}

func (f *funcRunningQueries) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	if f.cfg.Disabled {
		return nil, fmt.Errorf("running-queries function disabled in configuration")
	}
	return []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)}, nil
}

func (f *funcRunningQueries) Cleanup(context.Context) {}

func (f *funcRunningQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	if f.cfg.Disabled {
		return funcapi.UnavailableResponse("running-queries function has been disabled in configuration")
	}
	queryCtx, cancel := context.WithTimeout(ctx, f.cfg.Timeout.Duration())
	defer cancel()

	sortColumn := resolveSortColumn(runningQueriesColumns, params.Column("__sort"))
	if sortColumn == "" {
		return funcapi.InternalErrorResponse("no sortable columns available")
	}

	query := fmt.Sprintf(runningQueriesSQL, buildSelectClause(runningQueriesColumns), sortColumn, f.cfg.Limit)
	rows, err := f.db.QueryContext(queryCtx, query)
	if err != nil {
		return queryErrorResponse(queryCtx, "running queries", err)
	}
	defer rows.Close()

	data, err := scanRows(rows, runningQueriesColumns)
	if err != nil {
		return funcapi.InternalErrorResponse("%s", err)
	}
	return tableResponse(runningQueriesColumns, data, sortColumn, runningQueriesHelp, "No running queries found.")
}
