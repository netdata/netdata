// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdbfunc

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	runningQueriesMethodID      = "running-queries"
	runningQueriesHelp          = "Currently running queries from rethinkdb.jobs. WARNING: Query text may contain unmasked literals (potential PII)."
	runningQueriesDefaultSort   = "durationMs"
	runningQueriesMaxTextLength = 4096
)

func runningQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             runningQueriesMethodID,
		Name:           "Running Queries",
		UpdateEvery:    10,
		Help:           runningQueriesHelp,
		RequireCloud:   true,
		RequiredParams: runningQueriesParams(),
	}
}

func runningQueriesParams() []funcapi.ParamConfig {
	return []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcRunningQueries)(nil)

// funcRunningQueries serves the running-queries Function from the jobs table.
type funcRunningQueries struct {
	router *router
}

func newFuncRunningQueries(r *router) *funcRunningQueries {
	return &funcRunningQueries{
		router: r,
	}
}

// MethodParams implements funcapi.MethodHandler.
func (f *funcRunningQueries) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.RunningQueries.Disabled {
		return nil, errors.New("running-queries function disabled in configuration")
	}
	return runningQueriesParams(), nil
}

// Handle implements funcapi.MethodHandler. The only sort option is the default one.
func (f *funcRunningQueries) Handle(ctx context.Context, _ string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	cfg := f.router.cfg
	if cfg.RunningQueries.Disabled {
		return funcapi.UnavailableResponse("running-queries function has been disabled in configuration")
	}

	ctx, cancel := context.WithTimeout(ctx, cfg.runningQueriesTimeout())
	defer cancel()

	jobs, err := f.router.deps.Jobs(ctx)
	if err != nil {
		if errors.Is(err, ErrNotConnected) {
			return funcapi.UnavailableResponse("collector is still initializing, please retry in a few seconds")
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timed out")
		}
		return funcapi.InternalErrorResponse("jobs query failed: %v", err)
	}

	slices.SortStableFunc(jobs, func(a, b Job) int { return cmp.Compare(b.DurationSec, a.DurationSec) })
	jobs = jobs[:min(len(jobs), cfg.runningQueriesLimit())]

	data := make([][]any, 0, len(jobs))
	for _, job := range jobs {
		data = append(data, runningQueriesRow(job))
	}

	resp := &funcapi.FunctionResponse{
		Status:            200,
		Help:              runningQueriesHelp,
		Columns:           runningQueriesColumnSet().BuildColumns(),
		Data:              data,
		DefaultSortColumn: runningQueriesDefaultSort,
		RequiredParams:    runningQueriesParams(),
	}
	if len(jobs) == 0 {
		resp.Message = "No running queries found."
	}
	return resp
}

// Cleanup implements funcapi.MethodHandler.
func (f *funcRunningQueries) Cleanup(context.Context) {}

func runningQueriesRow(job Job) []any {
	row := make([]any, len(runningQueriesColumns))
	for i, col := range runningQueriesColumns {
		row[i] = col.value(job)
	}
	return row
}
