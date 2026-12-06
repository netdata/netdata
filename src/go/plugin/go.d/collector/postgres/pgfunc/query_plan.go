// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	queryPlanMethodID = "query-plan"
	queryPlanFunction = "postgres:" + queryPlanMethodID
	paramStatement    = "statement"
)

const queryPlanHelp = "Plans of a statement from the query statistics view. A recorded plan is one that executions " +
	"used, as pg_stat_monitor or Aurora PostgreSQL recorded it. The estimated generic plan is the plan PostgreSQL would " +
	"choose now for unknown parameter values, without running the statement."

const genericPlanHelp = "Estimated generic plan of a statement from the query statistics view: the plan PostgreSQL " +
	"would choose now for unknown parameter values, without running the statement. Executions can use other plans."

func queryPlanFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryPlanMethodID,
		Name:           "Query Plan",
		UpdateEvery:    300, // a plan seldom changes, and each refresh re-reads the view and plans again
		Help:           queryPlanHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		RequiredParams: []funcapi.ParamConfig{statementParam(nil), planParam(nil)},
	}
}

var _ funcapi.RawMethodHandler = (*funcQueryPlan)(nil)

// funcQueryPlan handles the "query-plan" function: a recorded or the estimated generic plan of one statement.
type funcQueryPlan struct {
	router *Router
}

func newFuncQueryPlan(r *Router) *funcQueryPlan {
	return &funcQueryPlan{
		router: r,
	}
}

func (f *funcQueryPlan) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (f *funcQueryPlan) Handle(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.InternalErrorResponse("%s takes raw requests only", queryPlanMethodID)
}

func (f *funcQueryPlan) Cleanup(context.Context) {}

// HandleRaw answers an info request with the selectors, and a data request with the chosen plan of the selected
// statement, or of the first statement with a plan to show when the request omits the statement.
func (f *funcQueryPlan) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if f.router.cfg.Functions.QueryPlan.Disabled {
		return funcapi.UnavailableResponse("query-plan function is disabled (functions.query_plan.disabled)")
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid request: %v", err)
	}
	requested, err := params.String(paramStatement)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid %s: %v", paramStatement, err)
	}

	var rowID, choice string
	if !req.Info {
		if params.Has(paramStatement) {
			var ok bool
			if rowID, ok = requestedRowID(requested); !ok {
				return funcapi.ErrorResponse(400, "invalid %s: not a statement ID", paramStatement)
			}
		}
		if choice, err = parsePlanChoice(params); err != nil {
			return funcapi.ErrorResponse(400, "invalid %s: %v", paramPlan, err)
		}
	}

	// The Functions controller runs the request under MethodTimeout; the timeout here names it in error messages.
	timeout := f.router.cfg.queryPlanTimeout()
	request, resp := f.resolveRequest(ctx, timeout, req.Info, rowID, choice)
	if resp != nil {
		return resp
	}
	switch {
	case req.Info:
		resp = &funcapi.FunctionResponse{Status: 200, Help: queryPlanHelp}
	case request.recorded != nil:
		resp = recordedPlanResponse(request)
	default:
		resp = f.genericPlanResponse(ctx, timeout, request)
		if resp.Status != 200 {
			return resp
		}
		resp.Help += request.noRecordedPlanNote()
	}
	resp.RequiredParams = request.selector()
	return resp
}

// queryPlanRequest holds the ranked previews and, for a data request, the statement and the plan to show.
type queryPlanRequest struct {
	listed            []viewStatement
	listedTime        float64 // total time of the listed statements, for their shares
	statement         *viewStatement
	sharedMetricsConn bool

	recorder  planRecorder
	choice    string                // the plan selector value
	plans     []recordedPlanSummary // the statement's recorded plan shapes, all of them
	planLimit int                   // how many of plans the plan selector lists
	recorded  *recordedPlanSummary  // the recorded plan to show; nil to explain the statement
}

// resolveRequest reads the server version, the statement selector and, for a data request, the requested
// statement and its recorded plans. It releases its connection before returning, so a plan request holds one
// connection at a time.
func (f *funcQueryPlan) resolveRequest(
	ctx context.Context,
	timeout functionTimeout,
	info bool,
	rowID string,
	choice string,
) (*queryPlanRequest, *funcapi.FunctionResponse) {
	conn, sharedMetricsConn, resp := f.router.conn(ctx, timeout)
	if resp != nil {
		return nil, resp
	}
	reader, resp := f.router.openStatsViewReader(ctx, conn, sharedMetricsConn, timeout, groupByRowID)
	if resp != nil {
		return nil, resp
	}
	defer reader.close()

	listed, err := reader.rankedStatements(ctx, f.router.cfg.topQueriesLimit())
	if err != nil {
		return nil, reader.readError(ctx, err, "failed to list statements")
	}
	request := &queryPlanRequest{
		listed:            listed,
		sharedMetricsConn: reader.sharedMetricsConn,
		recorder:          reader.recorded,
	}
	for _, stmt := range listed {
		request.listedTime += stmt.totalTime
	}
	if info {
		return request, nil
	}
	rule := selectionRule{acceptRecorded: choice != planChoiceGeneric}
	if rowID != "" {
		request.statement, resp = reader.requestedStatement(ctx, listed, rowID)
	} else {
		request.statement, resp = reader.firstEligibleStatement(ctx, listed, rule)
	}
	if resp != nil {
		return nil, resp
	}
	if resp := reader.choosePlan(ctx, request, choice, f.router.cfg.topQueriesLimit()); resp != nil {
		return nil, resp
	}
	return request, nil
}

func unsupportedPlanVersion(version int) *funcapi.FunctionResponse {
	if version >= pgVersion12 {
		return nil
	}
	return funcapi.UnavailableResponse(fmt.Sprintf(
		"query plans need PostgreSQL 12 or later; this server runs PostgreSQL %d", version/10000))
}

// genericPlanResponse shows the statement's estimated generic plan.
func (f *funcQueryPlan) genericPlanResponse(
	ctx context.Context,
	timeout functionTimeout,
	request *queryPlanRequest,
) *funcapi.FunctionResponse {
	stmt := request.statement
	generic, resp := f.router.planGeneric(ctx, timeout, stmt, request.sharedMetricsConn)
	if resp != nil {
		return resp
	}
	return planTableResponse(generic.help(stmt), generic.plan.Rows())
}

// help describes the plan: what it is, the statement, and what it was planned with.
func (g *genericPlan) help(stmt *viewStatement) string {
	version := g.startup.version
	route := "EXPLAIN (GENERIC_PLAN)"
	if version < pgVersion16 {
		route = "PREPARE with plan_cache_mode = force_generic_plan"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s Plan History events name this plan by its fingerprint, %s.\n", genericPlanHelp,
		explain.Fingerprint(g.plan.Rows()))
	fmt.Fprintf(&b, "For placeholders such as $1, PostgreSQL infers the type from the recorded SQL. "+
		"A different type in the original statement can change the comparison operator and whether PostgreSQL uses an index. "+
		"Planned with %s on PostgreSQL %d.\n\n", route, version/10000)
	value := g.path.value
	if value == "" {
		value = "(empty)"
	}
	fmt.Fprintf(&b, "Database: %s. Recorded role: %s. Planning role: %s. search_path: %s. Source: %s. Effective schemas: %s.\n",
		orUnknown(stmt.database), orUnknown(stmt.roleName), g.startup.planningRole, value, g.path.source, g.schemas)
	b.WriteString("The search path uses current defaults. The statistics view omits application-session overrides. Row-level security and other planner settings follow the planning session.\n")

	// The plan session sets plan_cache_mode and search_path itself; the route and the line above name them.
	var settings []string
	for key, value := range g.plan.Settings() {
		if key != "plan_cache_mode" && key != "search_path" {
			settings = append(settings, key+" = "+value)
		}
	}
	if len(settings) > 0 {
		slices.Sort(settings)
		fmt.Fprintf(&b, "Planner settings that differ from their defaults: %s.\n", strings.Join(settings, ", "))
	}
	if stmt.squashedList {
		b.WriteString("pg_stat_statements merged a list of constants into one placeholder, so this is the plan " +
			"for a one-element list.\n")
	}
	fmt.Fprintf(&b, "\nStatement: %s", strmutil.TruncateText(stmt.text, maxQueryTextLength))
	return b.String()
}
