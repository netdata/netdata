// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// mssqlFunctionTimeout is one Function's query budget together with its `functions.<option>`
// config key, so a timeout response can name the setting that controls it.
type mssqlFunctionTimeout struct {
	option string
	value  time.Duration
}

// contextError maps a context failure to the Function response for it, or returns nil
// when err is not a timeout or cancellation. The request reaches a handler only as a
// cancellation, so a deadline comes from the Function timeout.
func (t mssqlFunctionTimeout) contextError(ctx context.Context, err error) *funcapi.FunctionResponse {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return funcapi.ErrorResponse(
			504,
			"%s query timed out: the Function timeout is %s (functions.%s.timeout)",
			t.option,
			t.value,
			t.option,
		)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return funcapi.ErrorResponse(499, "query canceled")
	}
	return nil
}

// runFunction bounds a Function request by its own timeout and resolves the SQL engine
// edition through db, the pool of the Function, before collect runs edition-specific SQL.
func (r *router) runFunction(
	ctx context.Context,
	db Queryer,
	timeout mssqlFunctionTimeout,
	collect func(context.Context) *funcapi.FunctionResponse,
) *funcapi.FunctionResponse {
	if db == nil {
		return funcapi.UnavailableResponse(ErrNotInitialized.Error())
	}
	queryCtx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()
	if err := r.deps.EnsureServerInfo(queryCtx, db); err != nil {
		return timeout.serverInfoError(queryCtx, err)
	}
	return collect(queryCtx)
}

func (t mssqlFunctionTimeout) serverInfoError(ctx context.Context, err error) *funcapi.FunctionResponse {
	if errors.Is(err, ErrNotInitialized) {
		return funcapi.UnavailableResponse(ErrNotInitialized.Error())
	}
	if response := t.contextError(ctx, err); response != nil {
		return response
	}
	return funcapi.ErrorResponse(500, "failed to detect SQL engine edition: %v", err)
}

func (r *router) serverStatePermission() string {
	return r.deps.ServerInfo().serverStatePermission()
}

// serverStatePermission is the grant that server-wide views and Extended Events targets need.
func (s ServerInfo) serverStatePermission() string {
	if s.AzureSQLDatabase {
		return "VIEW DATABASE PERFORMANCE STATE"
	}
	if s.MajorVersion >= 16 {
		return "VIEW SERVER PERFORMANCE STATE"
	}
	return "VIEW SERVER STATE"
}

// router routes method calls to appropriate function handlers.
type router struct {
	deps Deps
	cfg  FunctionsConfig
	log  *logger.Logger

	queryStore *queryStore

	handlers map[string]funcapi.MethodHandler
}

func NewRouter(deps Deps, log *logger.Logger, cfg FunctionsConfig) funcapi.MethodHandler {
	return newRouter(deps, log, cfg)
}

func newRouter(deps Deps, log *logger.Logger, cfg FunctionsConfig) *router {
	r := &router{
		deps:       deps,
		log:        log,
		cfg:        cfg,
		queryStore: newQueryStore(deps),
		handlers:   make(map[string]funcapi.MethodHandler),
	}
	r.handlers[topQueriesMethodID] = newFuncTopQueries(r)
	r.handlers[queryHistoryMethodID] = newFuncQueryHistory(r)
	r.handlers[queryPlanMethodID] = newFuncQueryPlan(r)
	r.handlers[planHistoryMethodID] = newFuncPlanHistory(r)
	r.handlers[runningQueriesMethodID] = newFuncRunningQueries(r)
	r.handlers[deadlockInfoMethodID] = newFuncDeadlockInfo(r)
	r.handlers[errorInfoMethodID] = newFuncErrorInfo(r)
	return r
}

// Compile-time interface check.
var _ funcapi.RawMethodHandler = (*router)(nil)

func (r *router) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if h, ok := r.handlers[method]; ok {
		return h.MethodParams(ctx, method)
	}
	return nil, fmt.Errorf("unknown method: %s", method)
}

func (r *router) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if h, ok := r.handlers[method]; ok {
		return h.Handle(ctx, method, params)
	}
	return funcapi.NotFoundResponse(method)
}

// HandleRaw serves the methods that declare RawRequest.
func (r *router) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if h, ok := r.handlers[req.Method].(funcapi.RawMethodHandler); ok {
		return h.HandleRaw(ctx, req)
	}
	return funcapi.NotFoundResponse(req.Method)
}

func (r *router) Cleanup(ctx context.Context) {
	for _, h := range r.handlers {
		h.Cleanup(ctx)
	}
}

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		queryHistoryFunctionConfig(),
		queryPlanFunctionConfig(),
		planHistoryFunctionConfig(),
		runningQueriesFunctionConfig(),
		deadlockInfoFunctionConfig(),
		errorInfoFunctionConfig(),
	}
}
