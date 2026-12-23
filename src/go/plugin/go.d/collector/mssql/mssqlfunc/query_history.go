// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	queryHistoryMethodID = "query-history"
	queryHistoryHelp     = "SQL queries from Query Store that may have overlapped the selected timeframe. " +
		"Totals include whole intervals (1 hour by default) between Interval Start and Interval End. " +
		"Late finishes are estimated from execution times and durations. " +
		"An empty cell means that the value is not available. WARNING: Query text may contain unmasked literals (potential PII)."

	// queryHistoryDefaultRange applies to a request without `after`. It is the default Query Store interval.
	queryHistoryDefaultRange = time.Hour
)

var errQueryStoreNotSupported = errors.New("this server has no Query Store: it needs SQL Server 2016 or later")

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
		totalReads,
		totalColumn("totalWait", "Total Wait Time", queryStoreWaitColumn, queryStoreWaitExpression("rs.wait_ms")),
		totalColumn(
			"totalLockWait",
			"Total Lock Wait Time",
			queryStoreWaitColumn,
			queryStoreWaitExpression("rs.lock_wait_ms"),
		),
		queryColumn{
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
		},
	)
	return slices.Insert(cols, position("calls"), firstExecution, lastExecution, intervalStart, intervalEnd)
}()

func queryHistoryFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryHistoryMethodID,
		Name:           "Query History",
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
			return f.errorResponse(queryCtx, timeout, err)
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
			return f.errorResponse(queryCtx, timeout, err)
		}
		if err := reader.addConversions(queryCtx, rows, cols); err != nil {
			r.log.Debugf("query-history: implicit conversions are incomplete: %v", err)
		}

		cs := queryColumnSet(decorateQueryColumns(cols))
		columns := cs.BuildColumns()
		columns["rowOptions"] = funcapi.Column{
			Index:         cs.Len(),
			Name:          "rowOptions",
			Type:          funcapi.FieldTypeNone,
			Visualization: funcapi.FieldVisualRowOptions,
			Dummy:         true,
		}.BuildColumn()
		columns["rowId"] = funcapi.Column{
			Index:     cs.Len() + 1,
			Name:      "Row ID",
			Type:      funcapi.FieldTypeString,
			UniqueKey: true,
			Filter:    funcapi.FieldFilterNone,
		}.BuildColumn()
		return &funcapi.FunctionResponse{
			Status:            200,
			Help:              queryHistoryHelp,
			Columns:           columns,
			Data:              queryHistoryData(reader.missing, rows, cols),
			DefaultSortColumn: defaultSortColumn(sortParam),
			RequiredParams:    []funcapi.ParamConfig{sortParam},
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

// requestedTimeRange returns the timeframe of a request. Without before it ends now, and without after it is as long
// as defaultRange.
func requestedTimeRange(
	params funcapi.RawParams,
	now time.Time,
	defaultRange time.Duration,
) (after, before time.Time, err error) {
	requestedAfter, requestedBefore, err := params.TimeRange(now)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	before = now
	if requestedBefore != nil {
		before = time.Unix(*requestedBefore, 0)
	}
	after = before.Add(-defaultRange)
	if requestedAfter != nil {
		after = time.Unix(*requestedAfter, 0)
	}
	if after.After(before) {
		return time.Time{}, time.Time{}, errors.New("after must not be in the future")
	}
	return after, before, nil
}

// newReader returns a reader and the columns that this server supports.
func (f *funcQueryHistory) newReader(ctx context.Context) (*queryHistoryReader, []queryColumn, error) {
	store := f.router.queryStore
	supported, err := store.supported(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !supported {
		return nil, nil, errQueryStoreNotSupported
	}
	reader, err := newQueryHistoryReader(ctx, store)
	if err != nil {
		return nil, nil, err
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
		notice := make([]any, len(cols), len(cols)+2)
		notice[queryIndex] = text
		id := fmt.Sprintf("warning:%d", i)
		data = append(data, append(notice, map[string]any{"severity": "warning"}, id))
	}
	for _, row := range rows {
		// A plan belongs to one query in one database. The last plan therefore
		// distinguishes rows even when their displayed text is truncated.
		id := fmt.Sprintf("query:%s:%d", row.database.name, row.planID)
		data = append(data, append(row.values, map[string]any{"severity": "normal"}, id))
	}
	return data
}

func (f *funcQueryHistory) errorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	var unreadable *unreadableError
	switch {
	case errors.Is(err, errQueryStoreNotSupported):
		return funcapi.UnavailableResponse(err.Error())
	case errors.Is(err, errQueryStoreNotEnabled):
		return funcapi.UnavailableResponse(err.Error() + ". Turn it on with: ALTER DATABASE [YourDatabaseName] SET QUERY_STORE = ON;")
	case errors.As(err, &unreadable):
		if !unreadable.deniesAccess() {
			return funcapi.UnavailableResponse(unreadable.Error())
		}
		return f.permissionError(unreadable.Error())
	case isPermissionError(err):
		return f.permissionError(missingPermission)
	default:
		return funcapi.ErrorResponse(500, "failed to read Query Store: %v", err)
	}
}

func (f *funcQueryHistory) permissionError(reason string) *funcapi.FunctionResponse {
	return funcapi.ErrorResponse(403, "query-history requires %s. %s", f.router.serverStatePermission(), reason)
}
