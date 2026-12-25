// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	topQueriesMethodID = "top-queries"
	topQueriesName     = "Top Queries"

	queryTextWarning = "WARNING: Query text may contain unmasked literals (potential PII)."

	// topQueriesInfoHelp is for a dashboard that has no answer yet. The period is an option of the job.
	topQueriesInfoHelp = "The queries that cost the most, from Query Store. " +
		"The period is 7 days by default, and the time picker does not change it. " +
		"Use Query History for another period. " + queryTextWarning
	topQueriesPlanCacheNotice = "These numbers come from the plan cache and are lost when SQL Server restarts."
)

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           topQueriesName,
		UpdateEvery:    60, // the read can be expensive
		Help:           topQueriesInfoHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(queryColumns)},
	}
}

// funcTopQueries lists the queries that cost the most in the last days. Query Store answers, or the plan cache when no
// database has a Query Store that can be read.
type funcTopQueries struct {
	router    *router
	planCache *planCache
}

func newFuncTopQueries(r *router) *funcTopQueries {
	return &funcTopQueries{
		router:    r,
		planCache: newPlanCache(r.deps),
	}
}

var _ funcapi.RawMethodHandler = (*funcTopQueries)(nil)

func (f *funcTopQueries) Cleanup(context.Context) {}

func (f *funcTopQueries) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (f *funcTopQueries) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

// Discovery and the read share a single deadline. A saved sort may no longer be
// available after a source change, so distinguish it from an unknown ID.
func (f *funcTopQueries) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	var sort string
	if !req.Info {
		params, err := funcapi.ParseRawParams(req)
		if err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
		sort, err = params.String(paramSort)
		if err != nil {
			return funcapi.ErrorResponse(400, "%s", err)
		}
		if _, ok := querySortColumn(sort, queryColumns); !ok {
			return funcapi.ErrorResponse(400, "cannot sort by %q", sort)
		}
	}
	timeout := r.cfg.topQueriesTimeout()
	return r.runFunction(ctx, r.deps.DB(), timeout, func(queryCtx context.Context) *funcapi.FunctionResponse {
		source, err := f.openSource(queryCtx)
		if err != nil {
			return f.errorResponse(queryCtx, timeout, err)
		}
		if req.Info {
			return &funcapi.FunctionResponse{Status: 200, RequiredParams: []funcapi.ParamConfig{source.sortParam()}, Help: source.help}
		}
		response, err := f.read(queryCtx, source, sort)
		// With cached columns, only the read may discover that every database became unreadable.
		if _, unreadable := errors.AsType[*unreadableError](err); unreadable {
			source, err = f.openPlanCache(queryCtx, err)
			if err == nil {
				response, err = f.read(queryCtx, source, sort)
			}
		}
		if err != nil {
			return f.errorResponse(queryCtx, timeout, err)
		}
		return response
	})
}

// topQueriesSource is what answers a request.
type topQueriesSource struct {
	cols    []queryColumn
	history *queryHistoryReader // nil when the plan cache answers
	period  string              // period or last-execution filter shown in the sort choices
	help    string
	notices []string // tell why the plan cache answers
}

// openSource prefers Query Store, because the plan cache loses its statistics. A server without Query Store, before
// 2016, has only the plan cache.
func (f *funcTopQueries) openSource(ctx context.Context) (*topQueriesSource, error) {
	r := f.router
	history, cols, err := openQueryHistory(ctx, r.queryStore, topQueriesName, queryColumns)
	if err != nil {
		return f.openPlanCache(ctx, err)
	}
	period := topQueriesPeriod(r.cfg.topQueriesTimeWindowDays())
	return &topQueriesSource{
		cols:    cols,
		history: history,
		period:  period,
		help:    r.topQueriesHelp(period),
	}, nil
}

// openPlanCache returns err when it does not mean that Query Store has no data for the monitoring login.
func (f *funcTopQueries) openPlanCache(ctx context.Context, err error) (*topQueriesSource, error) {
	var why string
	var notices []string
	var unreadable *unreadableError
	switch {
	case errors.Is(err, errQueryStoreNotSupported):
		why = "This server has no Query Store."
	case errors.Is(err, errQueryStoreNotEnabled):
		why = "Query Store is off."
	case errors.As(err, &unreadable):
		why = "Netdata cannot read Query Store."
		notices = unreadable.missing.texts()
	default:
		return nil, err
	}
	cols, err := f.planCache.columns(ctx, queryColumns)
	if err != nil {
		return nil, err
	}
	period := "all cached plans"
	if days := f.router.cfg.topQueriesTimeWindowDays(); days > 0 {
		period = "ran in the " + topQueriesPeriod(days)
	}
	return &topQueriesSource{
		cols:   cols,
		period: period,
		help: "Plan cache (sys.dm_exec_query_stats), " + period + ". Totals cover all executions since each plan was cached. " +
			"The time picker does not change this filter. Statistics are lost on restart, recompilation or cache eviction. " + queryTextWarning,
		notices: slices.Insert(notices, 0, why+" "+topQueriesPlanCacheNotice),
	}, nil
}

// sortParam names the period in each choice, because the time picker of the dashboard shows another one.
func (s *topQueriesSource) sortParam() funcapi.ParamConfig {
	param := funcapi.BuildSortParam(s.cols)
	for i := range param.Options {
		param.Options[i].Name += ", " + s.period
	}
	return param
}

func (f *funcTopQueries) read(
	ctx context.Context,
	source *topQueriesSource,
	requestedSort string,
) (*funcapi.FunctionResponse, error) {
	r := f.router
	sort, ok := querySortColumn(requestedSort, source.cols)
	if !ok {
		sort, _ = querySortColumn("", source.cols)
	}
	days, limit := r.cfg.topQueriesTimeWindowDays(), r.cfg.topQueriesLimit()
	if source.history == nil {
		rows, err := f.planCache.read(ctx, source.cols, sort, days, limit)
		if err != nil {
			return nil, err
		}
		response := queryTableResponse(source.cols, sort, source.sortParam(), source.notices, rows)
		response.Help = source.help
		return response, nil
	}

	// Keep days at 24 hours across changes to the Agent's local UTC offset.
	now := time.Now().UTC()
	query := queryHistoryQuery{
		sort:   sort,
		after:  time.Unix(0, 0).UTC(),
		before: now,
	}
	if days > 0 {
		query.after = now.AddDate(0, 0, -days)
	}
	found, err := source.history.read(ctx, query, source.cols, limit)
	if err != nil {
		return nil, err
	}
	notices := source.history.missing.texts()
	response := queryTableResponse(source.cols, sort, source.sortParam(), notices, queryHistoryTableRows(found))
	response.Help = strings.TrimSpace(source.help + "\n\n" + source.history.offText())
	response.RowLinks = r.queryPlanLink("Query Plan", "Show the plans of this query", "")
	return response, nil
}

// topQueriesPeriod names the period. Zero days are all that Query Store has.
func topQueriesPeriod(days int) string {
	switch days {
	case 0:
		return "all history"
	case 1:
		return "last day"
	default:
		return fmt.Sprintf("last %d days", days)
	}
}

func (r *router) topQueriesHelp(period string) string {
	if r.cfg.topQueriesTimeWindowDays() > 0 {
		period = "the " + period
	}
	help := fmt.Sprintf("The queries that cost the most in %s, from Query Store. ", period) +
		"The time picker does not change this period. "
	if !r.cfg.QueryHistory.Disabled {
		help += "Use Query History for another period. "
	}
	return help + queryTextWarning
}

func (f *funcTopQueries) errorResponse(
	ctx context.Context,
	timeout mssqlFunctionTimeout,
	err error,
) *funcapi.FunctionResponse {
	if errors.Is(err, errPlanCacheNotUsable) {
		return funcapi.UnavailableResponse(err.Error())
	}
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	if errors.Is(err, errPlanCacheRead) && !isPermissionError(err) {
		return funcapi.ErrorResponse(500, "%v", err)
	}
	return f.router.queryStoreErrorResponse(ctx, timeout, err)
}
