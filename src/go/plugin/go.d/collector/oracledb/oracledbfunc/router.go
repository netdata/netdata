// SPDX-License-Identifier: GPL-3.0-or-later

// Package oracledbfunc implements the Oracle DB query Functions.
package oracledbfunc

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Deps is the read-only part of the job's SQL pool used by the query handlers.
type Deps interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Methods returns the Functions every oracledb job offers.
func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		runningQueriesFunctionConfig(),
	}
}

type router map[string]funcapi.MethodHandler

// NewRouter returns the Function handler of a job. timeout is the job timeout, which a Function uses when it has
// none of its own.
func NewRouter(db Deps, cfg Config, timeout confopt.Duration) funcapi.MethodHandler {
	return router{
		topQueriesMethodID: &funcTopQueries{
			db:  db,
			cfg: cfg.TopQueries.withDefaults(timeout),
		},
		runningQueriesMethodID: &funcRunningQueries{
			db:  db,
			cfg: cfg.RunningQueries.withDefaults(timeout),
		},
	}
}

func (r router) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if h, ok := r[method]; ok {
		return h.MethodParams(ctx, method)
	}
	return nil, fmt.Errorf("unknown method: %s", method)
}

func (r router) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if h, ok := r[method]; ok {
		return h.Handle(ctx, method, params)
	}
	return funcapi.NotFoundResponse(method)
}

func (r router) Cleanup(ctx context.Context) {
	for _, h := range r {
		h.Cleanup(ctx)
	}
}
