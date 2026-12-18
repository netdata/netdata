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

type Config struct {
	TopQueries     QueryConfig `yaml:"top_queries,omitempty" json:"top_queries"`
	RunningQueries QueryConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

type QueryConfig struct {
	Disabled bool             `yaml:"disabled" json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty" json:"limit"`
}

const DefaultLimit = 500

func (cfg QueryConfig) withDefaults(timeout confopt.Duration) QueryConfig {
	if cfg.Timeout == 0 {
		cfg.Timeout = timeout
	}
	if cfg.Limit <= 0 {
		cfg.Limit = DefaultLimit
	}
	return cfg
}

type router map[string]funcapi.MethodHandler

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

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		runningQueriesFunctionConfig(),
	}
}
