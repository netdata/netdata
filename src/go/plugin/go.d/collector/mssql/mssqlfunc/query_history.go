// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	queryHistoryMethodID = "query-history"
	queryHistoryName     = "Query History"
	queryHistoryHelp     = "SQL queries from Query Store that may have overlapped the selected timeframe. " +
		"Totals include whole intervals (1 hour by default) between Interval Start and Interval End. " +
		"Late finishes are estimated from execution times and durations. " +
		"An empty cell means that the value is not available. WARNING: Query text may contain unmasked literals (potential PII)."

	// queryHistoryDefaultRange applies to a request without `after`. It is the default Query Store interval.
	queryHistoryDefaultRange = time.Hour
)

// queryHistoryColumns adds to the query statistics when each query ran, its totals and its waits.
var queryHistoryColumns = func() []queryColumn {
	timeColumn := func(id, name string, summary funcapi.FieldSummary) queryColumn {
		return queryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      id,
				Tooltip:   name,
				Type:      funcapi.FieldTypeTimestamp,
				Visible:   true,
				Transform: funcapi.FieldTransformDatetime,
				Sort:      funcapi.FieldSortDescending,
				Summary:   summary,
				Filter:    funcapi.FieldFilterRange,
			},
		}
	}
	firstExecution := timeColumn("firstExecution", "First Execution", funcapi.FieldSummaryMin)
	firstExecution.DBColumn = "first_execution_time"
	lastExecution := timeColumn("lastExecution", "Last Execution", funcapi.FieldSummaryMax)
	lastExecution.DBColumn = "last_execution_time"
	lastExecution.sortOpt = true
	lastExecution.sortLbl = "Most recently executed queries"
	intervalStart := timeColumn("intervalStart", "Interval Start", funcapi.FieldSummaryMin)
	intervalStart.DBColumn = "runtime_stats_interval_id"
	intervalStart.expression = unixMilliseconds("MIN(rs.interval_start)")
	intervalEnd := timeColumn("intervalEnd", "Interval End", funcapi.FieldSummaryMax)
	intervalEnd.DBColumn = "runtime_stats_interval_id"
	intervalEnd.expression = unixMilliseconds("MAX(rs.interval_end)")

	totalColumn := func(id, name, dbColumn, expression string) queryColumn {
		return queryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:          id,
				Tooltip:       name,
				Type:          funcapi.FieldTypeDuration,
				Units:         "milliseconds",
				DecimalPoints: 2,
				Visible:       true,
				Transform:     funcapi.FieldTransformDuration,
				Sort:          funcapi.FieldSortDescending,
				Summary:       funcapi.FieldSummarySum,
				Filter:        funcapi.FieldFilterRange,
			},
			DBColumn:   dbColumn,
			expression: expression,
			sortOpt:    true,
			sortLbl:    "Top queries by " + name,
		}
	}
	totalReads := totalColumn(
		"totalReads",
		"Total Logical Reads",
		"avg_logical_io_reads",
		"CONVERT(BIGINT, ROUND(SUM(rs.avg_logical_io_reads * rs.count_executions), 0))",
	)
	totalReads.Type = funcapi.FieldTypeInteger
	totalReads.Units = ""
	totalReads.DecimalPoints = 0
	totalReads.Transform = funcapi.FieldTransformNumber

	cols := slices.Clone(queryColumns)
	position := func(id string) int {
		return slices.IndexFunc(cols, func(c queryColumn) bool { return c.Name == id })
	}
	// Query hashes are shared by different texts and databases. Notices have no hash.
	cols[position("queryHash")].UniqueKey = false
	cols[position("query")].expression = fmt.Sprintf("LEFT(rs.query_sql_text, %d)", maxQueryTextLength+1)
	cols = slices.Insert(
		cols,
		position("totalTime")+1,
		totalColumn(
			"totalCpu",
			"Total CPU Time",
			"avg_cpu_time",
			"SUM(rs.avg_cpu_time * rs.count_executions) / 1000.0",
		),
		totalColumn(
			"totalLockWait",
			"Total Lock Wait Time",
			queryStoreWaitColumn,
			queryStoreWaitExpression("rs.lock_wait_ms"),
		),
		totalColumn("totalWait", "Total Wait Time", queryStoreWaitColumn, queryStoreWaitExpression("rs.wait_ms")),
		totalReads,
	)
	conversion := queryColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      queryHistoryConversionColumn,
			Tooltip:   "Implicit Conversion",
			Type:      funcapi.FieldTypeString,
			Visible:   true,
			Transform: funcapi.FieldTransformNone,
			Sort:      funcapi.FieldSortAscending,
			Summary:   funcapi.FieldSummaryCount,
			Filter:    funcapi.FieldFilterMultiselect,
		},
		expression: "CAST(NULL AS NVARCHAR(1))", // Filled from the last plan after ranking.
		IsIdentity: true,
	}
	return slices.Insert(
		cols,
		position("database")+1,
		conversion,
		lastExecution,
		firstExecution,
		intervalStart,
		intervalEnd,
	)
}()

func queryHistoryFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryHistoryMethodID,
		Name:           queryHistoryName,
		UpdateEvery:    10,
		Help:           queryHistoryHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		HasHistory:     true,
		AcceptedParams: []string{funcapi.ParamAfter, funcapi.ParamBefore},
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(queryHistoryColumns)},
	}
}

// funcQueryHistory lists the queries that Query Store recorded in a requested time range.
type funcQueryHistory struct {
	router *router
}

func newFuncQueryHistory(r *router) *funcQueryHistory {
	return &funcQueryHistory{
		router: r,
	}
}

var _ funcapi.RawMethodHandler = (*funcQueryHistory)(nil)

// MethodParams and Handle serve structured requests only; HandleRaw answers for this method.
func (f *funcQueryHistory) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (f *funcQueryHistory) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (f *funcQueryHistory) Cleanup(context.Context) {}

func (f *funcQueryHistory) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.QueryHistory.Disabled {
		return funcapi.UnavailableResponse("query-history function has been disabled in configuration")
	}
	var query queryHistoryQuery
	if !req.Info {
		var err error
		if query, err = parseQueryHistoryQuery(req, time.Now()); err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
	}

	timeout := r.cfg.queryHistoryTimeout()
	return r.runFunction(ctx, r.deps.DB(), timeout, func(queryCtx context.Context) *funcapi.FunctionResponse {
		reader, cols, err := f.newReader(queryCtx)
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, timeout, err)
		}
		sortParam := funcapi.BuildSortParam(cols)
		if req.Info {
			return &funcapi.FunctionResponse{
				Status:         200,
				RequiredParams: []funcapi.ParamConfig{sortParam},
			}
		}

		if query.sort == "" {
			query.sort = defaultSortColumn(sortParam)
		}
		if resolveSortColumn(query.sort, cols) != query.sort {
			return funcapi.ErrorResponse(400, "cannot sort by %q on this server", query.sort)
		}
		rows, err := reader.read(queryCtx, query, cols, r.cfg.queryHistoryLimit())
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, timeout, err)
		}
		if err := reader.addConversions(queryCtx, rows, cols); err != nil {
			r.log.Debugf("query-history: implicit conversions are incomplete: %v", err)
		}

		cs := queryColumnSet(decorateQueryColumns(cols))
		columns := cs.BuildColumns()
		addRowColumns(columns, cs.Len())
		columns[statementIDColumn] = linkColumn(cs.Len()+2, "Statement ID")
		columns[planIDColumn] = linkColumn(cs.Len()+3, "Plan ID")
		return &funcapi.FunctionResponse{
			Status:            200,
			Help:              queryHistoryHelp,
			Columns:           columns,
			Data:              queryHistoryData(reader.missing, rows, cols),
			DefaultSortColumn: defaultSortColumn(sortParam),
			RequiredParams:    []funcapi.ParamConfig{sortParam},
			RowLinks:          r.queryPlanLink("Query Plan", "Show the plan of the last run of this query", planIDColumn),
			ChartingConfig:    cs.BuildCharting(),
		}
	})
}

type queryHistoryQuery struct {
	sort          string // empty selects the default
	after, before time.Time
}

func parseQueryHistoryQuery(req funcapi.RawMethodRequest, now time.Time) (queryHistoryQuery, error) {
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return queryHistoryQuery{}, err
	}
	sort, err := params.String(paramSort)
	if err != nil {
		return queryHistoryQuery{}, err
	}
	after, before, err := requestedTimeRange(params, now, queryHistoryDefaultRange)
	if err != nil {
		return queryHistoryQuery{}, err
	}
	return queryHistoryQuery{
		sort:   sort,
		after:  after,
		before: before,
	}, nil
}

// newReader returns a reader and the columns that this server supports.
func (f *funcQueryHistory) newReader(ctx context.Context) (*queryHistoryReader, []queryColumn, error) {
	store, err := newQueryStoreReader(ctx, f.router.queryStore, queryHistoryName)
	if err != nil {
		return nil, nil, err
	}
	reader := &queryHistoryReader{
		queryStoreReader: store,
	}
	available, err := reader.columns(ctx)
	if err != nil {
		return nil, nil, err
	}
	return reader, availableQueryColumns(queryHistoryColumns, statsSourceQueryStore, available), nil
}

// queryHistoryData returns the rows of the response. What is missing comes first, because the dashboard keeps the
// order and ignores the message of a response with rows.
func queryHistoryData(missing missingData, rows []queryHistoryRow, cols []queryColumn) [][]any {
	data := make([][]any, 0, len(missing)+len(rows))
	queryIndex := slices.IndexFunc(cols, func(c queryColumn) bool { return c.Name == "query" })
	for i, text := range missing.texts() {
		notice := make([]any, len(cols), len(cols)+4)
		notice[queryIndex] = text
		id := fmt.Sprintf("warning:%d", i)
		data = append(data, append(notice, rowSeverity("warning"), id, noStatementID, nil))
	}
	for _, row := range rows {
		// A plan belongs to one query in one database. The last plan therefore
		// distinguishes rows even when their displayed text is truncated.
		id := fmt.Sprintf("query:%s:%d", row.database.name, row.planID)
		statement := queryStoreStatement{
			database: row.database.name,
			queryID:  row.queryID,
		}
		plan := strconv.FormatInt(row.planID, 10)
		data = append(data, append(row.values, rowSeverity("normal"), id, statement.optionID(), plan))
	}
	return data
}
