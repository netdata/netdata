// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"fmt"
	"strconv"
	"sync"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// router routes method calls to the Function handlers and owns the detection caches they share.
type router struct {
	deps Deps
	cfg  Config

	// Detection results live for the job runtime. The lock is never held across a query, so a request
	// waiting for the pool keeps honoring its own deadline; concurrent first calls may probe twice.
	mu            sync.RWMutex
	serverVersion int                                      // 0 until detected
	statsSource   queryStatsSourceName                     // positive results only
	statsColumns  map[queryStatsSourceName]map[string]bool // view columns per detected source

	handlers map[string]funcapi.MethodHandler
}

func NewRouter(deps Deps, cfg Config) funcapi.MethodHandler {
	return newRouter(deps, cfg)
}

func newRouter(deps Deps, cfg Config) *router {
	r := &router{
		deps:         deps,
		cfg:          cfg,
		statsColumns: make(map[queryStatsSourceName]map[string]bool),
		handlers:     make(map[string]funcapi.MethodHandler),
	}
	r.handlers[topQueriesMethodID] = newFuncTopQueries(r)
	r.handlers[runningQueriesMethodID] = newFuncRunningQueries(r)
	return r
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*router)(nil)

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

func (r *router) Cleanup(ctx context.Context) {
	for _, h := range r.handlers {
		h.Cleanup(ctx)
	}
}

// Methods returns the Function declarations of a postgres job.
func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		runningQueriesFunctionConfig(),
	}
}

// version returns the server version number (for example 170002), querying it on first use.
func (r *router) version(ctx context.Context, db Queryer) (int, error) {
	r.mu.RLock()
	v := r.serverVersion
	r.mu.RUnlock()
	if v != 0 {
		return v, nil
	}

	var s string
	if err := db.QueryRowContext(ctx, "SHOW server_version_num").Scan(&s); err != nil {
		return 0, fmt.Errorf("querying server version: %w", err)
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("parsing server version %q: %v", s, err)
	}

	r.mu.Lock()
	r.serverVersion = v
	r.mu.Unlock()
	return v, nil
}

const (
	pgVersion10 = 10_00_00
	pgVersion13 = 13_00_00
	pgVersion14 = 14_00_00
)
