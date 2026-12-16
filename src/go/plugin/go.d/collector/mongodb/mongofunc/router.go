// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// router routes method calls to the matching Function handler.
type router struct {
	handlers map[string]funcapi.MethodHandler
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*router)(nil)

// Methods returns the Functions every mongodb job exposes.
func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
	}
}

// NewRouter returns the method handler serving Methods for one job.
func NewRouter(deps Deps, cfg Config) funcapi.MethodHandler {
	return &router{
		handlers: map[string]funcapi.MethodHandler{
			topQueriesMethodID: newFuncTopQueries(deps, cfg),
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
}
