// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Router serves a job's PostgreSQL Functions and provides the planning operations used by Plan History.
type Router struct {
	deps Deps
	cfg  Config

	// Detection results live for the job runtime. The lock is never held across a query, so a request
	// waiting for the pool keeps honoring its own deadline; concurrent first calls may probe twice.
	mu            sync.RWMutex
	serverVersion int                                      // 0 until detected
	statsSource   queryStatsSource                         // positive results only
	statsColumns  map[queryStatsSourceName]map[string]bool // view columns per detected source

	handlers map[string]funcapi.MethodHandler
}

func NewRouter(deps Deps, cfg Config) *Router {
	r := &Router{
		deps:         deps,
		cfg:          cfg,
		statsColumns: make(map[queryStatsSourceName]map[string]bool),
		handlers:     make(map[string]funcapi.MethodHandler),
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
		return r.cfg.topQueriesTimeout().value
	case runningQueriesMethodID:
		return r.cfg.runningQueriesTimeout().value
	case queryPlanMethodID:
		return r.cfg.queryPlanTimeout().value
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

// conn returns a connection for one request, or the response that reports why there is none.
func (r *Router) conn(ctx context.Context, timeout functionTimeout) (*sql.Conn, bool, *funcapi.FunctionResponse) {
	conn, usingMetrics, err := r.deps.Conn(ctx)
	switch {
	case err == nil:
		return conn, usingMetrics, nil
	case errors.Is(err, ErrNotReady):
		return nil, false, funcapi.UnavailableResponse("collector is still initializing, please retry in a few seconds")
	default:
		return nil, false, timeout.queryError(ctx, err, "connecting to PostgreSQL")
	}
}

// version returns the server version number (for example 170002), querying it on first use.
func (r *Router) version(ctx context.Context, db Queryer) (int, error) {
	r.mu.RLock()
	v := r.serverVersion
	r.mu.RUnlock()
	if v != 0 {
		return v, nil
	}

	v, err := readServerVersion(ctx, db)
	if err != nil {
		return 0, err
	}

	r.mu.Lock()
	r.serverVersion = v
	r.mu.Unlock()
	return v, nil
}

const serverVersionSQL = "SHOW server_version_num"

func readServerVersion(ctx context.Context, db Queryer) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, serverVersionSQL).Scan(&version)
	return version, err
}

const (
	pgVersion10 = 10_00_00
	pgVersion12 = 12_00_00
	pgVersion13 = 13_00_00
	pgVersion14 = 14_00_00
	pgVersion16 = 16_00_00
	pgVersion17 = 17_00_00
)
