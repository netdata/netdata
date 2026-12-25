// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// router routes method calls to the matching Function handler.
type router struct {
	db       *lazyDB
	handlers map[string]funcapi.MethodHandler
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*router)(nil)

// Methods returns the Functions every yugabytedb job exposes.
func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		runningQueriesFunctionConfig(),
	}
}

// NewRouter returns the method handler serving Methods for one job. A Function without a timeout of its own uses the
// given one.
func NewRouter(deps Deps, cfg FunctionsConfig, timeout time.Duration) funcapi.MethodHandler {
	db := &lazyDB{
		deps: deps,
	}
	return &router{
		db: db,
		handlers: map[string]funcapi.MethodHandler{
			topQueriesMethodID:     newFuncTopQueries(db, cfg.TopQueries, timeout),
			runningQueriesMethodID: newFuncRunningQueries(db, cfg.RunningQueries, timeout),
		},
	}
}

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
	r.db.close()
}
