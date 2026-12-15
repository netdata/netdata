// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	topQueriesMethodID  = "top-queries"
	topQueriesParamSort = "__sort"
	topQueriesHelp      = "Top queries from MongoDB Profiler (system.profile). " +
		"WARNING: Query text may contain unmasked literals (potential PII). " +
		"Requires profiling enabled on target databases (db.setProfilingLevel)."
)

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(topQueriesColumns)},
	}
}

// funcTopQueries shows the slowest operations that the profiler recorded in the monitored databases.
type funcTopQueries struct {
	deps     Deps
	profiler profiler

	disabled bool
	timeout  time.Duration
	limit    int

	columnsMu sync.Mutex
	columns   []topQueriesColumn // nil until detected
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

func newFuncTopQueries(deps Deps, cfg Config) *funcTopQueries {
	return &funcTopQueries{
		deps: deps,
		profiler: systemProfile{
			deps: deps,
		},
		disabled: cfg.Functions.TopQueries.Disabled,
		timeout:  cfg.topQueriesTimeout(),
		limit:    cfg.topQueriesLimit(),
	}
}

func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	if f.disabled {
		return nil, errors.New("top-queries function disabled in configuration")
	}

	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	databases, err := f.userDatabases(ctx)
	if err != nil {
		return nil, err
	}
	columns, err := f.availableColumns(ctx, databases)
	if err != nil {
		return nil, err
	}
	return []funcapi.ParamConfig{funcapi.BuildSortParam(columns)}, nil
}

func (f *funcTopQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	if f.disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}

	ctx, cancel := context.WithTimeout(ctx, f.timeout)
	defer cancel()

	databases, err := f.userDatabases(ctx)
	if err != nil {
		return funcapi.InternalErrorResponse("failed to list databases: %v", err)
	}
	columns, err := f.availableColumns(ctx, databases)
	if err != nil {
		return queryTimeoutResponse()
	}

	sortColumn := topQueriesSortColumn(params.Column(topQueriesParamSort))
	result, err := f.readProfiles(ctx, databases, sortColumn.field)
	if err != nil {
		return queryTimeoutResponse()
	}
	if resp := result.failure(); resp != nil {
		return resp
	}

	operations := result.operations
	slices.SortStableFunc(operations, func(a, b profiledOperation) int {
		return cmp.Compare(sortColumn.sortKey(&b), sortColumn.sortKey(&a)) // descending
	})

	return topQueriesResponse(columns, operations[:min(len(operations), f.limit)])
}

func (f *funcTopQueries) Cleanup(context.Context) {}

// userDatabases leaves out the databases where MongoDB keeps its own data.
func (f *funcTopQueries) userDatabases(ctx context.Context) ([]string, error) {
	names, err := f.deps.ListDatabaseNames(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(names, func(name string) bool {
		return name == "admin" || name == "local" || name == "config"
	}), nil
}

// availableColumns returns the columns whose fields the server writes, which depends on its version. It detects them
// once, from the last operation each database recorded. It fails only when the request runs out of time.
func (f *funcTopQueries) availableColumns(ctx context.Context, databases []string) ([]topQueriesColumn, error) {
	f.columnsMu.Lock()
	defer f.columnsMu.Unlock()

	if f.columns != nil {
		return f.columns, nil
	}

	// The profiler writes these for every operation.
	fields := map[string]bool{"ts": true, "op": true, "ns": true, "command": true, "millis": true}
	for _, database := range databases {
		names, err := f.profiler.lastOperationFields(ctx, database)
		if err != nil {
			continue // the profiler never ran there, or the job may not read it
		}
		for _, name := range names {
			fields[name] = true
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	f.columns = slices.DeleteFunc(slices.Clone(topQueriesColumns), func(c topQueriesColumn) bool {
		return !fields[c.field]
	})
	return f.columns, nil
}

// profileResult is what a request read from the profiler of every database.
type profileResult struct {
	operations []profiledOperation
	read       int      // databases read
	disabled   []string // databases with profiling disabled
	failed     []string
}

// readProfiles skips the databases it cannot read. It fails only when the request runs out of time.
func (f *funcTopQueries) readProfiles(
	ctx context.Context,
	databases []string,
	sortField string,
) (profileResult, error) {
	var result profileResult

	for _, database := range databases {
		operations, err := f.profiler.topOperations(ctx, database, sortField, f.limit)
		switch {
		case err == nil:
			result.read++
			result.operations = append(result.operations, operations...)
		case errors.Is(err, errProfilingDisabled):
			result.disabled = append(result.disabled, database)
		case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
			return result, err
		default:
			f.deps.Debugf("failed to query system.profile in %s: %v", database, err)
			result.failed = append(result.failed, database)
		}
	}

	return result, nil
}

// failure returns the response that explains why there is nothing to show, or nil.
func (r profileResult) failure() *funcapi.FunctionResponse {
	switch {
	case r.read == 0 && len(r.failed) > 0 && len(r.disabled) > 0:
		return funcapi.ErrorResponse(503,
			"No databases could be queried successfully. Failed: %v. Profiling disabled: %v.", r.failed, r.disabled)
	case r.read == 0 && len(r.failed) > 0:
		return funcapi.ErrorResponse(500, "failed to query all databases: %v", r.failed)
	case len(r.operations) == 0 && len(r.failed) == 0 && len(r.disabled) > 0:
		return funcapi.ErrorResponse(503,
			"Database profiling is disabled. Enable it with: db.setProfilingLevel(1, {slowms: 100}). "+
				"Disabled databases: %v", r.disabled)
	default:
		return nil
	}
}

func queryTimeoutResponse() *funcapi.FunctionResponse {
	return funcapi.ErrorResponse(504, "query timed out")
}

func topQueriesResponse(columns []topQueriesColumn, operations []profiledOperation) *funcapi.FunctionResponse {
	data := make([][]any, 0, len(operations))
	for i := range operations {
		row := make([]any, 0, len(columns))
		for _, column := range columns {
			row = append(row, column.value(&operations[i]))
		}
		data = append(data, row)
	}

	columnSet := topQueriesColumnSet(columns)
	resp := &funcapi.FunctionResponse{
		Status:            200,
		Help:              topQueriesHelp,
		Columns:           columnSet.BuildColumns(),
		Data:              data,
		DefaultSortColumn: topQueriesDefaultSort,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(columns)},
		ChartingConfig:    columnSet.BuildCharting(),
	}
	if len(operations) == 0 {
		resp.Message = "No slow queries found. Profiling may be disabled or no queries exceeded the slowms threshold."
	}
	return resp
}
