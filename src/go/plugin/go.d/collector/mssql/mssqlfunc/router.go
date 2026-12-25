// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// runFunction bounds a Function request by its own timeout and resolves the SQL engine
// edition through db, the pool of the Function, before collect runs edition-specific SQL.
func (r *router) runFunction(
	ctx context.Context,
	db Queryer,
	timeout functionTimeout,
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

// rawFunction has the other methods of a Function with raw requests. HandleRaw answers instead of MethodParams and
// Handle, and there is nothing to clean up.
type rawFunction struct{}

func (rawFunction) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	return nil, fmt.Errorf("method %s takes raw requests", method)
}

func (rawFunction) Handle(_ context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.NotFoundResponse(method)
}

func (rawFunction) Cleanup(context.Context) {}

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
