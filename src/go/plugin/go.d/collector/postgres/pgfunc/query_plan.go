// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	queryPlanMethodID = "query-plan"
	paramStatement    = "statement"
)

const queryPlanHelp = "Estimated generic plan of a statement from the query statistics view: the plan PostgreSQL " +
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
		RequiredParams: []funcapi.ParamConfig{statementParam(nil)},
	}
}

var _ funcapi.RawMethodHandler = (*funcQueryPlan)(nil)

// funcQueryPlan handles the "query-plan" function: the estimated generic plan of one statement.
type funcQueryPlan struct {
	router *router
}

func newFuncQueryPlan(r *router) *funcQueryPlan {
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

// HandleRaw answers an info request with the statement selector, and a data request with the plan of the selected
// statement, or of the first explainable one when the request omits the statement.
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

	var rowID string
	if !req.Info && params.Has(paramStatement) {
		var ok bool
		if rowID, ok = requestedRowID(requested); !ok {
			return funcapi.ErrorResponse(400, "invalid %s: not a statement ID", paramStatement)
		}
	}

	timeout := f.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	selection, resp := f.readPlanSelection(ctx, timeout, req.Info, rowID)
	if resp != nil {
		return resp
	}
	if req.Info {
		resp = &funcapi.FunctionResponse{Status: 200, Help: queryPlanHelp}
	} else {
		resp = f.explain(ctx, timeout, selection)
		if resp.Status != 200 {
			return resp
		}
	}
	resp.RequiredParams = selection.selector()
	return resp
}

// readPlanSelection reads the server version, the statement selector and, for a data request, the requested statement. It
// releases its connection before returning, so a plan request holds one connection at a time.
func (f *funcQueryPlan) readPlanSelection(
	ctx context.Context,
	timeout functionTimeout,
	info bool,
	rowID string,
) (*planSelection, *funcapi.FunctionResponse) {
	read, resp := f.router.beginStatsRead(ctx, timeout)
	if resp != nil {
		return nil, resp
	}
	defer read.close()

	var version int
	var encoding string
	err := read.tx.QueryRowContext(ctx, `SELECT current_setting('server_version_num'), current_setting('server_encoding')`).Scan(&version, &encoding)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "failed to read the listing server version and encoding")
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return nil, resp
	}

	if encoding == "SQL_ASCII" {
		return nil, funcapi.UnavailableResponse("Query Plan requires a listing database with a declared character encoding. The listing database uses SQL_ASCII.")
	}
	source, resp := f.openStatementSource(ctx, read.tx, timeout, version)
	if resp != nil {
		return nil, resp
	}
	listed, err := source.rankedStatements(ctx, f.router.cfg.topQueriesLimit())
	if err != nil {
		return nil, source.readError(ctx, timeout, err, "failed to list statements")
	}
	selection := &planSelection{
		options:               make([]funcapi.ParamOption, len(listed)),
		usedMetricsConnection: read.usingMetrics,
	}
	for i, stmt := range listed {
		selection.options[i] = stmt.option(stmt.listingReason())
	}
	if info {
		return selection, nil
	}
	if rowID != "" {
		selection.statement, resp = source.requestedStatement(ctx, timeout, listed, rowID)
	} else {
		selection.statement, resp = source.firstEligibleStatement(ctx, timeout, listed, selection.options)
	}
	if resp != nil {
		return nil, resp
	}
	return selection, nil
}

func unsupportedPlanVersion(version int) *funcapi.FunctionResponse {
	if version >= pgVersion12 {
		return nil
	}
	return funcapi.UnavailableResponse(fmt.Sprintf(
		"query plans need PostgreSQL 12 or later; this server runs PostgreSQL %d", version/10000))
}
