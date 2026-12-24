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
	topQueriesMethodID = "top-queries"
	topQueriesName     = "Top Queries"

	queryTextWarning = "WARNING: Query text may contain unmasked literals (potential PII)."

	// topQueriesInfoHelp is for a dashboard that has no answer yet. The period is an option of the job.
	topQueriesInfoHelp = "The queries that cost the most, from Query Store. " +
		"The period is 7 days by default, and the time picker does not change it. " +
		"Use Query History for another period. " + queryTextWarning
	topQueriesHelpPlanCache = "Top SQL queries from the plan cache (sys.dm_exec_query_stats), used because Query Store is unavailable or disabled on this server. " +
		"Statistics cover only plans that are cached right now and are lost on restart, recompilation or cache eviction, so they are not query history. " +
		queryTextWarning

	topQueriesPlanCacheNotice = "These numbers come from the plan cache and are lost when SQL Server restarts."
)

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           topQueriesName,
		UpdateEvery:    10,
		Help:           topQueriesInfoHelp,
		RequireCloud:   true,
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

var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

func (f *funcTopQueries) Cleanup(context.Context) {}

// MethodParams returns the sort choices of the server.
func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	r := f.router
	if r.deps.DB() == nil {
		return nil, ErrNotInitialized
	}
	if r.cfg.TopQueries.Disabled {
		return nil, errors.New("top-queries function disabled in configuration")
	}
	ctx, cancel := context.WithTimeout(ctx, r.cfg.topQueriesTimeout().value)
	defer cancel()
	if err := r.deps.EnsureServerInfo(ctx, r.deps.DB()); err != nil {
		return nil, nil
	}
	source, err := f.openSource(ctx)
	switch {
	case err == nil:
		return []funcapi.ParamConfig{source.sortParam()}, nil
	case errors.Is(err, errPlanCacheNotUsable):
		return nil, err
	default:
		// An error here is a 503 for the caller. Handle meets the same problem and tells 499, 500 and 504 apart.
		return nil, nil
	}
}

func (f *funcTopQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	timeout := r.cfg.topQueriesTimeout()
	return r.runFunction(ctx, r.deps.DB(), timeout, func(queryCtx context.Context) *funcapi.FunctionResponse {
		response, err := f.answer(queryCtx, params.GetOne(paramSort))
		if err != nil {
			return f.errorResponse(queryCtx, timeout, err)
		}
		return response
	})
}

// answer reads the plan cache when Query Store cannot be read. An earlier request may have found the columns. Then only
// the read finds out that no database can be read.
func (f *funcTopQueries) answer(ctx context.Context, sort string) (*funcapi.FunctionResponse, error) {
	source, err := f.openSource(ctx)
	if err != nil {
		return nil, err
	}
	response, err := f.read(ctx, source, sort)
	if _, ok := errors.AsType[*unreadableError](err); !ok {
		return response, err
	}
	if source, err = f.openPlanCache(ctx, err); err != nil {
		return nil, err
	}
	return f.read(ctx, source, sort)
}

// topQueriesSource is what answers a request.
type topQueriesSource struct {
	cols    []queryColumn
	history *queryHistoryReader // nil when the plan cache answers
	period  string              // for the sort choices, empty when the plan cache answers
	notices []string            // tell why the plan cache answers
}

// openSource prefers Query Store, because the plan cache loses its statistics. A server without Query Store, before
// 2016, has only the plan cache.
func (f *funcTopQueries) openSource(ctx context.Context) (*topQueriesSource, error) {
	r := f.router
	history, cols, err := openQueryHistory(ctx, r.queryStore, topQueriesName, queryColumns)
	if err != nil {
		return f.openPlanCache(ctx, err)
	}
	return &topQueriesSource{
		cols:    cols,
		history: history,
		period:  topQueriesPeriod(r.cfg.topQueriesTimeWindowDays()),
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
	return &topQueriesSource{
		cols:    cols,
		notices: slices.Insert(notices, 0, why+" "+topQueriesPlanCacheNotice),
	}, nil
}

// sortParam names the period in each choice, because the time picker of the dashboard shows another one.
func (s *topQueriesSource) sortParam() funcapi.ParamConfig {
	param := funcapi.BuildSortParam(s.cols)
	if s.period != "" {
		for i := range param.Options {
			param.Options[i].Name += ", " + s.period
		}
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
		response.Help = topQueriesHelpPlanCache
		return response, nil
	}

	now := time.Now()
	query := queryHistoryQuery{
		sort:   sort,
		after:  time.Unix(0, 0),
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
	response.Help = r.topQueriesHelp(source.period)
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
