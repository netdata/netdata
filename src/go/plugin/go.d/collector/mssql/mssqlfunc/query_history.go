// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	queryHistoryMethodID = "query-history"
	queryHistoryHelp     = "SQL queries that finished in the selected timeframe, from Query Store. Query Store keeps totals per interval, 1 hour by default, so the numbers can cover whole intervals, and a query that finished both before and after the timeframe is listed too. WARNING: Query text may contain unmasked literals (potential PII)."

	// queryHistoryDefaultRange applies to a request without `after`. It is the default Query Store interval.
	queryHistoryDefaultRange = time.Hour
)

var errQueryStoreNotSupported = errors.New("this server has no Query Store: it needs SQL Server 2016 or later")

// queryHistoryColumns adds to the query statistics when each query ran.
var queryHistoryColumns = slices.Insert(
	slices.Clone(queryColumns),
	slices.IndexFunc(queryColumns, func(c queryColumn) bool { return !c.IsIdentity }),
	queryColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "firstExecution",
			Tooltip:   "First Execution",
			Type:      funcapi.FieldTypeTimestamp,
			Visible:   true,
			Transform: funcapi.FieldTransformDatetime,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMin,
			Filter:    funcapi.FieldFilterRange,
		},
		DBColumn: "first_execution_time",
	},
	queryColumn{
		ColumnMeta: funcapi.ColumnMeta{
			Name:      "lastExecution",
			Tooltip:   "Last Execution",
			Type:      funcapi.FieldTypeTimestamp,
			Visible:   true,
			Transform: funcapi.FieldTransformDatetime,
			Sort:      funcapi.FieldSortDescending,
			Summary:   funcapi.FieldSummaryMax,
			Filter:    funcapi.FieldFilterRange,
		},
		DBColumn: "last_execution_time",
		sortOpt:  true,
		sortLbl:  "Most recently executed queries",
	},
)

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
		cols, err := f.availableColumns(queryCtx)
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
		data, err := f.readRows(queryCtx, query, cols)
		if err != nil {
			return f.errorResponse(queryCtx, timeout, err)
		}

		cs := queryColumnSet(decorateQueryColumns(cols))
		return &funcapi.FunctionResponse{
			Status:            200,
			Help:              queryHistoryHelp,
			Columns:           cs.BuildColumns(),
			Data:              data,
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

func (f *funcQueryHistory) availableColumns(ctx context.Context) ([]queryColumn, error) {
	store := f.router.queryStore
	supported, err := store.supported(ctx)
	if err != nil {
		return nil, err
	}
	if !supported {
		return nil, errQueryStoreNotSupported
	}
	available, err := store.columns(ctx)
	if err != nil {
		return nil, err
	}
	return availableQueryColumns(queryHistoryColumns, statsSourceQueryStore, available), nil
}

func (f *funcQueryHistory) readRows(ctx context.Context, query queryHistoryQuery, cols []queryColumn) ([][]any, error) {
	statement := f.router.queryStore.buildSQL(cols, query.sort, queryStoreTimeRange, f.router.cfg.queryHistoryLimit())
	rows, err := f.router.deps.DB().QueryContext(
		ctx,
		statement,
		sql.Named("after", query.after),
		sql.Named("before", query.before),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanQueryRows(rows, cols)
}

func (f *funcQueryHistory) errorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	switch {
	case errors.Is(err, errQueryStoreNotSupported):
		return funcapi.UnavailableResponse(err.Error())
	case errors.Is(err, errQueryStoreNotEnabled):
		return funcapi.UnavailableResponse(err.Error() + ". Turn it on with: ALTER DATABASE [YourDatabaseName] SET QUERY_STORE = ON;")
	case isPermissionError(err):
		return funcapi.ErrorResponse(403, "%s", f.permissionMessage())
	default:
		return funcapi.ErrorResponse(500, "failed to read Query Store: %v", err)
	}
}

func (f *funcQueryHistory) permissionMessage() string {
	info := f.router.deps.ServerInfo()
	if info.AzureSQLDatabase {
		return "query-history requires VIEW DATABASE PERFORMANCE STATE"
	}
	permission := "VIEW SERVER STATE"
	if info.MajorVersion >= 16 {
		permission = "VIEW SERVER PERFORMANCE STATE"
	}
	return fmt.Sprintf("query-history requires %s, and a database user for the monitoring login in every user database with Query Store on", permission)
}
