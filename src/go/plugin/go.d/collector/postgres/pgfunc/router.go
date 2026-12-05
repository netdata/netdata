// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Router serves a job's PostgreSQL Functions and provides the planning operations used by Plan History.
type Router struct {
	deps     Deps
	cfg      Config
	handlers map[string]funcapi.MethodHandler
}

func NewRouter(deps Deps, cfg Config) *Router {
	r := &Router{
		deps:     deps,
		cfg:      cfg,
		handlers: make(map[string]funcapi.MethodHandler),
	}
	r.handlers[topQueriesMethodID] = newFuncTopQueries(r)
	r.handlers[runningQueriesMethodID] = newFuncRunningQueries(r)
	r.handlers[queryPlanMethodID] = newFuncQueryPlan(r)
	return r
}

// Compile-time interface check.
var _ funcapi.MethodTimeoutHandler = (*Router)(nil)
var _ funcapi.RawMethodHandler = (*Router)(nil)

// MethodTimeout gives each request one budget: the Functions controller runs MethodParams and Handle under one
// deadline, so the detection in Top Queries MethodParams and the query in Handle share the configured timeout.
func (r *Router) MethodTimeout(method string) time.Duration {
	switch method {
	case topQueriesMethodID:
		return r.cfg.topQueriesTimeout().duration
	case runningQueriesMethodID:
		return r.cfg.jobTimeout().duration
	case queryPlanMethodID:
		return r.cfg.queryPlanTimeout().duration
	}
	return 0
}

func (r *Router) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if h, ok := r.handlers[method]; ok {
		return h.MethodParams(ctx, method)
	}
	return nil, fmt.Errorf("unknown method: %s", method)
}

func (r *Router) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if h, ok := r.handlers[method]; ok {
		return h.Handle(ctx, method, params)
	}
	return funcapi.NotFoundResponse(method)
}

// HandleRaw routes a raw request to a handler that takes raw requests.
func (r *Router) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if h, ok := r.handlers[req.Method].(funcapi.RawMethodHandler); ok {
		return h.HandleRaw(ctx, req)
	}
	return funcapi.NotFoundResponse(req.Method)
}

func (r *Router) Cleanup(ctx context.Context) {
	for _, h := range r.handlers {
		h.Cleanup(ctx)
	}
}

// Methods returns the Function declarations of a postgres job.
func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		runningQueriesFunctionConfig(),
		queryPlanFunctionConfig(),
	}
}

// resolveSortColumn returns the requested sort option when the columns offer it, else the default one.
func resolveSortColumn[T funcapi.SortableColumn](requested string, cols []T) T {
	var fallback T
	var found bool
	for _, col := range cols {
		if !col.IsSortOption() {
			continue
		}
		if col.ColumnName() == requested {
			return col
		}
		if !found || col.IsDefaultSort() {
			fallback, found = col, true
		}
	}
	return fallback
}

// conn returns a connection for one request, or the response that reports why there is none.
func (r *Router) conn(ctx context.Context, timeout functionTimeout) (*sql.Conn, bool, *funcapi.FunctionResponse) {
	conn, sharedMetricsConn, err := r.deps.Conn(ctx)
	switch {
	case err == nil:
		return conn, sharedMetricsConn, nil
	case errors.Is(err, ErrNotReady):
		return nil, false, funcapi.UnavailableResponse("collector is still initializing, please retry in a few seconds")
	default:
		return nil, false, timeout.queryError(ctx, err, "connecting to PostgreSQL")
	}
}

const (
	maxQueryTextLength = 4096
	paramSort          = "__sort"
)

const (
	pgVersion10 = 10_00_00
	pgVersion12 = 12_00_00
	pgVersion13 = 13_00_00
	pgVersion14 = 14_00_00
	pgVersion16 = 16_00_00
	pgVersion17 = 17_00_00
)
