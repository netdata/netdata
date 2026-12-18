// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"context"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const topQueriesMethodID = "top-queries"

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           "Top SQL statements from V$SQLSTATS. WARNING: Query text may contain unmasked literals (potential PII).",
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(topQueriesColumns)},
	}
}

var topQueriesColumns = []queryColumn{
	{ColumnMeta: funcapi.ColumnMeta{Name: "sqlId", Tooltip: "SQL ID", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformText, UniqueKey: true, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, SelectExpr: "s.sql_id"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Visible: true, Sortable: false, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformSQL, Sticky: true, FullWidth: true, Wrap: true}, SelectExpr: "s.sql_text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "schema", Tooltip: "Schema", Type: funcapi.FieldTypeString, Visible: true, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformText, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, GroupBy: &funcapi.GroupByOptions{IsDefault: true}}, SelectExpr: "s.parsing_schema_name"},

	{ColumnMeta: funcapi.ColumnMeta{Name: "executions", Tooltip: "Executions", Type: funcapi.FieldTypeInteger, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "Calls", Title: "Executions", IsDefault: true}}, SelectExpr: "NVL(s.executions, 0)", sortOpt: true, sortLbl: "Top queries by Executions"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "totalTime", Tooltip: "Total Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", DecimalPoints: 2, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDuration, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "Time", Title: "Execution Time", IsDefault: true}}, SelectExpr: "NVL(s.elapsed_time, 0) / 1000", sortOpt: true, defaultSort: true, sortLbl: "Top queries by Total Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "avgTime", Tooltip: "Avg Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", DecimalPoints: 2, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDuration, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMean, Chart: &funcapi.ChartOptions{Group: "Time", Title: "Execution Time"}}, SelectExpr: "CASE WHEN NVL(s.executions,0) = 0 THEN 0 ELSE (s.elapsed_time / s.executions) / 1000 END", sortOpt: true, sortLbl: "Top queries by Avg Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "cpuTime", Tooltip: "CPU Time", Type: funcapi.FieldTypeDuration, Units: "milliseconds", DecimalPoints: 2, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDuration, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "CPU", Title: "CPU Time"}}, SelectExpr: "NVL(s.cpu_time, 0) / 1000", sortOpt: true, sortLbl: "Top queries by CPU Time"},

	{ColumnMeta: funcapi.ColumnMeta{Name: "bufferGets", Tooltip: "Buffer Gets", Type: funcapi.FieldTypeInteger, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "IO", Title: "I/O"}}, SelectExpr: "NVL(s.buffer_gets, 0)", sortOpt: true, sortLbl: "Top queries by Buffer Gets"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "diskReads", Tooltip: "Disk Reads", Type: funcapi.FieldTypeInteger, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "IO", Title: "I/O"}}, SelectExpr: "NVL(s.disk_reads, 0)", sortOpt: true, sortLbl: "Top queries by Disk Reads"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "rowsProcessed", Tooltip: "Rows Processed", Type: funcapi.FieldTypeInteger, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "Rows", Title: "Rows"}}, SelectExpr: "NVL(s.rows_processed, 0)", sortOpt: true, sortLbl: "Top queries by Rows Processed"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "parseCalls", Tooltip: "Parse Calls", Type: funcapi.FieldTypeInteger, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummarySum, Chart: &funcapi.ChartOptions{Group: "Parse", Title: "Parse Calls"}}, SelectExpr: "NVL(s.parse_calls, 0)", sortOpt: true, sortLbl: "Top queries by Parse Calls"},

	{ColumnMeta: funcapi.ColumnMeta{Name: "module", Tooltip: "Module", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformText, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, GroupBy: &funcapi.GroupByOptions{}}, SelectExpr: "s.module", RequiresColumn: "MODULE"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "action", Tooltip: "Action", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformText, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, GroupBy: &funcapi.GroupByOptions{}}, SelectExpr: "s.action", RequiresColumn: "ACTION"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "lastActiveTime", Tooltip: "Last Active", Type: funcapi.FieldTypeString, Visible: false, Sortable: false, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformText}, SelectExpr: "TO_CHAR(CAST(s.last_active_time AS TIMESTAMP), 'YYYY-MM-DD\"T\"HH24:MI:SS.FF3')", RequiresColumn: "LAST_ACTIVE_TIME"},
}

type topQueriesLayout struct {
	cols []queryColumn
	join string
}

// funcTopQueries handles the top-queries function.
type funcTopQueries struct {
	db  Deps
	cfg QueryConfig
}

func (f *funcTopQueries) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if f.cfg.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	queryCtx, cancel := context.WithTimeout(ctx, f.cfg.Timeout.Duration())
	defer cancel()
	cols := f.layout(queryCtx).cols
	return []funcapi.ParamConfig{funcapi.BuildSortParam(cols)}, nil
}

func (f *funcTopQueries) Cleanup(ctx context.Context) {}

func (f *funcTopQueries) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if f.cfg.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	queryCtx, cancel := context.WithTimeout(ctx, f.cfg.Timeout.Duration())
	defer cancel()

	layout := f.layout(queryCtx)
	cols := layout.cols
	limit := f.cfg.Limit

	sortColumn := resolveSortColumn(cols, params.Column("__sort"))
	if sortColumn == "" {
		return funcapi.InternalErrorResponse("no sortable columns available")
	}

	joinClause := ""
	if layout.join != "" {
		joinClause = "\n" + layout.join
	}
	query := fmt.Sprintf(`
SELECT %s
FROM v$sqlstats s
%s
WHERE NVL(s.executions, 0) > 0
ORDER BY %s DESC NULLS LAST
FETCH FIRST %d ROWS ONLY
`, buildSelectClause(cols), joinClause, sortColumn, limit)

	rows, err := f.db.QueryContext(queryCtx, query)
	if err != nil {
		if queryCtx.Err() == context.DeadlineExceeded {
			return funcapi.ErrorResponse(504, "query timed out")
		}
		return funcapi.InternalErrorResponse("top queries query failed: %v", err)
	}
	defer rows.Close()

	data, err := scanRows(rows, cols)
	if err != nil {
		return funcapi.InternalErrorResponse("%s", err)
	}

	cs := columnSet(cols)
	if len(data) == 0 {
		return &funcapi.FunctionResponse{
			Status:            200,
			Message:           "No SQL statements found.",
			Help:              "Top SQL statements from V$SQLSTATS",
			Columns:           cs.BuildColumns(),
			Data:              [][]any{},
			DefaultSortColumn: sortColumn,
			RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
			ChartingConfig:    cs.BuildCharting(),
		}
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              "Top SQL statements from V$SQLSTATS. WARNING: Query text may contain unmasked literals (potential PII).",
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: sortColumn,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
		ChartingConfig:    cs.BuildCharting(),
	}
}

func (f *funcTopQueries) layout(ctx context.Context) topQueriesLayout {
	available, err := f.fetchSQLStatsColumns(ctx)
	if err != nil {
		// If the probe fails, keep the standard columns and omit optional ones.
		cols := make([]queryColumn, 0, len(topQueriesColumns))
		for _, col := range topQueriesColumns {
			if col.RequiresColumn == "" {
				cols = append(cols, col)
			}
		}
		return topQueriesLayout{cols: cols}
	}
	return f.buildLayout(available)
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

func (f *funcTopQueries) buildLayout(available map[string]bool) topQueriesLayout {
	schemaExpr, schemaJoin := f.resolveSchemaExpr(available)
	filtered := make([]queryColumn, 0, len(topQueriesColumns))
	for _, col := range topQueriesColumns {
		if col.Name == "schema" {
			if schemaExpr == "" {
				continue
			}
			col.SelectExpr = schemaExpr
		}
		if col.RequiresColumn != "" && !available[strings.ToUpper(col.RequiresColumn)] {
			continue
		}
		filtered = append(filtered, col)
	}
	return topQueriesLayout{cols: filtered, join: schemaJoin}
}

func (f *funcTopQueries) resolveSchemaExpr(available map[string]bool) (string, string) {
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
