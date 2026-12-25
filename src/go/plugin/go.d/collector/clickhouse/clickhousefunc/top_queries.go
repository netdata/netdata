// SPDX-License-Identifier: GPL-3.0-or-later

package clickhousefunc

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	topQueriesMethodID      = "top-queries"
	topQueriesHelp          = "Top SQL queries from ClickHouse system.query_log"
	topQueriesMaxTextLength = 4096
)

// errNoQueryLog is a lasting condition, unlike a failure to query the columns of the table.
var errNoQueryLog = errors.New(
	"system.query_log not available: the table does not exist or the user has no SELECT privilege on it",
)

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

// funcTopQueries aggregates the finished queries of system.query_log by query pattern.
type funcTopQueries struct {
	router *router
}

func newFuncTopQueries(r *router) *funcTopQueries {
	return &funcTopQueries{
		router: r,
	}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.TopQueries.Disabled {
		return nil, errors.New("top-queries function disabled in configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, f.router.cfg.topQueriesTimeout())
	defer cancel()

	logColumns, err := f.queryLogColumns(ctx)
	if errors.Is(err, errNoQueryLog) {
		return nil, err
	}
	if err != nil {
		// The declared options apply. Handle queries the columns again and reports the failure with its own status.
		return nil, nil
	}
	return []funcapi.ParamConfig{funcapi.BuildSortParam(supportedColumns(logColumns))}, nil
}

func (f *funcTopQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	if f.router.cfg.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}

	ctx, cancel := context.WithTimeout(ctx, f.router.cfg.topQueriesTimeout())
	defer cancel()

	logColumns, err := f.queryLogColumns(ctx)
	if errors.Is(err, errNoQueryLog) {
		return funcapi.UnavailableResponse(err.Error())
	}
	if err != nil {
		return queryErrorResponse(ctx, err)
	}

	columns := supportedColumns(logColumns)
	columnSet := topQueriesColumnSet(columns)
	sortColumn := resolveSortColumn(params.Column("__sort"), columnSet)

	var result queryResult
	query := buildTopQueriesSQL(columns, groupColumn(logColumns), sortColumn, f.router.cfg.topQueriesLimit())
	if err := f.router.deps.QueryJSON(ctx, query, &result); err != nil {
		return queryErrorResponse(ctx, err)
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              topQueriesHelp,
		Columns:           columnSet.BuildColumns(),
		Data:              result.rows(columns),
		DefaultSortColumn: sortColumn,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(columns)},
		ChartingConfig:    columnSet.BuildCharting(),
	}
}

func (f *funcTopQueries) Cleanup(context.Context) {}

func queryErrorResponse(ctx context.Context, err error) *funcapi.FunctionResponse {
	// The HTTP client has the timeout of the job, which can end the query before the context does.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return funcapi.ErrorResponse(504, "query timed out")
	}
	return funcapi.ErrorResponse(500, "query failed: %v", err)
}

// queryLogColumns returns the columns of system.query_log, which depend on the server version. ClickHouse creates the
// table after the first logged query, and lists its columns only to users with SELECT on it.
func (f *funcTopQueries) queryLogColumns(ctx context.Context) (map[string]bool, error) {
	const query = "SELECT name FROM system.columns WHERE database = 'system' AND table = 'query_log'"

	var result queryResult
	if err := f.router.deps.QueryJSON(ctx, query, &result); err != nil {
		return nil, fmt.Errorf("system.query_log not available: failed to query system.columns: %w", err)
	}

	columns := make(map[string]bool, len(result.Data))
	for _, row := range result.Data {
		if name, ok := row["name"].(string); ok {
			columns[name] = true
		}
	}
	if len(columns) == 0 {
		return nil, errNoQueryLog
	}
	return columns, nil
}

// groupColumn returns the query pattern hash, or the query text on servers that do not log the hash.
func groupColumn(logColumns map[string]bool) string {
	if logColumns["normalized_query_hash"] {
		return "normalized_query_hash"
	}
	return "query"
}

func resolveSortColumn(requested string, columns funcapi.ColumnSet[topQueriesColumn]) string {
	for _, name := range []string{requested, "totalTime"} {
		if columns.ContainsColumn(name) {
			return name
		}
	}
	return "calls" // does not need a column of system.query_log
}

func buildTopQueriesSQL(columns []topQueriesColumn, groupBy, sortBy string, limit int) string {
	fields := make([]string, 0, len(columns))
	for _, col := range columns {
		fields = append(fields, fmt.Sprintf("%s AS `%s`", col.selectExpr, col.Name))
	}
	return fmt.Sprintf(
		"SELECT %s FROM system.query_log WHERE type = 'QueryFinish' GROUP BY %s ORDER BY `%s` DESC LIMIT %d",
		strings.Join(fields, ", "), groupBy, sortBy, limit,
	)
}

// queryResult is a result in the JSON format of ClickHouse.
type queryResult struct {
	Data []map[string]any `json:"data"`
}

func (r queryResult) rows(columns []topQueriesColumn) [][]any {
	rows := make([][]any, 0, len(r.Data))
	for _, data := range r.Data {
		row := make([]any, len(columns))
		for i, col := range columns {
			row[i] = col.cell(data[col.Name])
		}
		rows = append(rows, row)
	}
	return rows
}

// cell converts a JSON value to the type of the column. A value that does not fit the type becomes its zero value.
func (c topQueriesColumn) cell(value any) any {
	switch c.Type {
	case funcapi.FieldTypeInteger:
		return toInt(value)
	case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		return toFloat(value)
	}
	text, _ := value.(string)
	if c.Name == "query" {
		return strmutil.TruncateText(text, topQueriesMaxTextLength)
	}
	return text
}

// ClickHouse returns a 64-bit integer as a JSON string or as a number, depending on the server version and the
// output_format_json_quote_64bit_integers setting.

func toInt(value any) int64 {
	switch v := value.(type) {
	case float64:
		return int64(v)
	case string:
		if i, err := strconv.ParseInt(v, 10, 64); err == nil {
			return i
		}
	}
	return 0
}

func toFloat(value any) float64 {
	switch v := value.(type) {
	case float64:
		return v
	case string:
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return 0
}
