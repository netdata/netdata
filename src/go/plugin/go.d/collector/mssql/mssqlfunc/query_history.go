// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	queryHistoryMethodID = "query-history"
	queryHistoryName     = "Query History"
	queryHistoryHelp     = "SQL queries from Query Store that may have overlapped the selected timeframe. " +
		"Totals include whole intervals (1 hour by default) between Interval Start and Interval End. " +
		"Late finishes are estimated from execution times and durations. " +
		"An empty cell means that the value is not available. " + queryTextWarning

	// queryHistoryDefaultRange applies to a request without `after`. It is the default Query Store interval.
	queryHistoryDefaultRange = time.Hour
)

// queryHistoryColumns adds to the columns of Top Queries all waits, implicit conversions, and when each query ran.
var queryHistoryColumns = func() []queryColumn {
	timeColumn := func(id, name, storeColumn, time string, summary funcapi.FieldSummary) queryColumn {
		return queryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      name,
				Tooltip:   name,
				Type:      funcapi.FieldTypeTimestamp,
				Visible:   true,
				Transform: funcapi.FieldTransformDatetime,
				Sort:      funcapi.FieldSortDescending,
				Summary:   summary,
				Filter:    funcapi.FieldFilterRange,
			},
			id:          id,
			storeColumn: storeColumn,
			expression:  unixMilliseconds(time),
		}
	}
	lastExecution := timeColumn(
		"lastExecution",
		"Last Execution",
		"last_execution_time",
		"MAX(rs.last_execution_time)",
		funcapi.FieldSummaryMax,
	)
	lastExecution.sortChoice = true
	totalWait := totalTimeColumn("totalWait", "Total Wait", "Total Wait Time").ofWaits("rs.wait_ms")
	totalWait.Chart = nil // it includes the lock waits, which have a chart

	cols := slices.Insert(slices.Clone(queryColumns), queryColumnIndex(queryColumns, queryColumnLockWait)+1, totalWait)
	return slices.Insert(
		cols,
		queryColumnIndex(cols, queryColumnDatabase)+1,
		queryColumn{
			ColumnMeta: funcapi.ColumnMeta{
				Name:      "Implicit Conversion",
				Tooltip:   "Implicit Conversion",
				Type:      funcapi.FieldTypeString,
				Visible:   true,
				Transform: funcapi.FieldTransformNone,
				Sort:      funcapi.FieldSortAscending,
				Summary:   funcapi.FieldSummaryCount,
				Filter:    funcapi.FieldFilterMultiselect,
			},
			id:         queryColumnConversion,
			expression: "CAST(NULL AS NVARCHAR(1))", // Filled from the last plan after ranking.
			identity:   true,
		},
		lastExecution,
		timeColumn(
			"firstExecution",
			"First Execution",
			"first_execution_time",
			"MIN(rs.first_execution_time)",
			funcapi.FieldSummaryMin,
		),
		timeColumn(
			"intervalStart",
			"Interval Start",
			"runtime_stats_interval_id",
			"MIN(rs.interval_start)",
			funcapi.FieldSummaryMin,
		),
		timeColumn(
			"intervalEnd",
			"Interval End",
			"runtime_stats_interval_id",
			"MAX(rs.interval_end)",
			funcapi.FieldSummaryMax,
		),
	)
}()

func queryHistoryFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryHistoryMethodID,
		Name:           queryHistoryName,
		UpdateEvery:    60, // the read can be expensive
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
		reader, cols, err := openQueryHistory(queryCtx, r.queryStore, queryHistoryName, queryHistoryColumns)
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

		sort, ok := querySortColumn(query.sort, cols)
		if !ok {
			return funcapi.ErrorResponse(400, "cannot sort by %q on this server", query.sort)
		}
		query.sort = sort
		found, err := reader.read(queryCtx, query, cols, r.cfg.queryHistoryLimit())
		if err != nil {
			return r.queryStoreErrorResponse(queryCtx, timeout, err)
		}
		if err := reader.addConversions(queryCtx, found, cols); err != nil {
			r.log.Debugf("query-history: implicit conversions are incomplete: %v", err)
		}
		response := queryTableResponse(cols, sort, sortParam, reader.missing.texts(), queryHistoryTableRows(found))
		response.Help = strings.TrimSpace(queryHistoryHelp + "\n\n" + reader.offText())
		response.RowLinks = append(
			r.queryPlanLink("Query Plan", "Show the plan of the last run of this query", planIDColumn),
			r.planHistoryLink()...,
		)
		return response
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
