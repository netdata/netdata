// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	queryPlanMethodID = "query-plan"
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
		UpdateEvery:    60,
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

	timeout := f.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.duration)
	defer cancel()

	selection, resp := f.resolveRequest(ctx, timeout, req.Info, rowID, choice)
	if resp != nil {
		return resp
	}
	switch {
	case req.Info:
		resp = &funcapi.FunctionResponse{Status: 200, Help: queryPlanHelp}
	case selection.recorded != nil:
		resp = recordedPlanResponse(selection)
	default:
		resp = f.genericPlanResponse(ctx, timeout, selection)
		if resp.Status != 200 {
			return resp
		}
		resp.Help += selection.noRecordedPlanNote()
	}
	resp.RequiredParams = selection.selector()
	return resp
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
	read, resp := f.router.beginStatsRead(ctx, timeout)
	if resp != nil {
		return nil, resp
	}
	defer read.close()
	source, resp := f.router.openListingSource(ctx, read.tx, timeout, groupByRowID)
	if resp != nil {
		return nil, resp
	}

	listed, err := source.rankedStatements(ctx, f.router.cfg.topQueriesLimit())
	if err != nil {
		return nil, source.readError(ctx, timeout, err, "failed to list statements")
	}
	selection := &queryPlanRequest{
		options:           make([]funcapi.ParamOption, len(listed)),
		sharedMetricsConn: read.sharedMetricsConn,
		recordedSource:    source.recorded,
	}
	for i, stmt := range listed {
		selection.options[i] = stmt.option(stmt.refusalReason())
	}
	if info {
		return selection, nil
	}
	filter := selectionRule{acceptRecorded: choice != planChoiceGeneric}
	if rowID != "" {
		selection.statement, resp = source.requestedStatement(ctx, timeout, listed, rowID)
	} else {
		selection.statement, resp = source.firstEligibleStatement(ctx, timeout, listed, selection.options, filter)
	}
	if resp != nil {
		return nil, resp
	}
	if resp := source.choosePlan(ctx, timeout, selection, choice, f.router.cfg.topQueriesLimit()); resp != nil {
		return nil, resp
	}
	return selection, nil
}

// openListingSource checks the listing server of a statistics read and opens its statement source.
func (r *Router) openListingSource(ctx context.Context, tx *sql.Tx, timeout functionTimeout, scope statementGrouping) (*statsViewReader, *funcapi.FunctionResponse) {
	var version int
	var encoding string
	err := tx.QueryRowContext(ctx, `SELECT current_setting('server_version_num'), current_setting('server_encoding')`).Scan(&version, &encoding)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "failed to read the listing server version and encoding")
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return nil, resp
	}
	if encoding == "SQL_ASCII" {
		return nil, funcapi.UnavailableResponse("Query Plan requires a listing database with a declared character encoding. The listing database uses SQL_ASCII.")
	}
	return r.openStatementSource(ctx, tx, timeout, version, scope)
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
	selection *queryPlanRequest,
) *funcapi.FunctionResponse {
	stmt := selection.statement
	generic, resp := f.router.planGeneric(ctx, timeout, stmt, selection.sharedMetricsConn)
	if resp != nil {
		return resp
	}
	cs := planColumnSet()
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              planHelp(generic.version, stmt, generic.planningRole, generic.path, generic.schemas, generic.plan),
		Columns:           cs.BuildColumns(),
		Data:              planData(generic.plan.Rows()),
		DefaultSortColumn: "rowId",
	}
}
