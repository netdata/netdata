// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	runningQueriesMethodID = "running-queries"
	runningQueriesHelp     = "SQL queries that run now, nested under the session that blocks them. " +
		"Also lists idle sessions that block others or hold an open transaction. " + queryTextWarning

	// runningQueriesLimit is the highest number of rows. Sessions that block a listed one count too.
	runningQueriesLimit = 500
)

func runningQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             runningQueriesMethodID,
		Name:           "Running Queries",
		UpdateEvery:    10,
		Help:           runningQueriesHelp,
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)},
	}
}

// funcRunningQueries lists what runs now and which session blocks which.
type funcRunningQueries struct {
	router *router
}

func newFuncRunningQueries(r *router) *funcRunningQueries {
	return &funcRunningQueries{
		router: r,
	}
}

var _ funcapi.MethodHandler = (*funcRunningQueries)(nil)

func (f *funcRunningQueries) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.RunningQueries.Disabled {
		return nil, errors.New("running-queries function disabled in configuration")
	}
	return []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)}, nil
}

func (f *funcRunningQueries) Cleanup(context.Context) {}

func (f *funcRunningQueries) Handle(
	ctx context.Context,
	_ string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	r := f.router
	if r.cfg.RunningQueries.Disabled {
		return funcapi.UnavailableResponse("running-queries function has been disabled in configuration")
	}
	sortCol := runningQueriesSortColumn(params.GetOne(paramSort))
	timeout := r.cfg.runningQueriesTimeout()
	queryCtx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	var rows []*sessionRow
	var failure *funcapi.FunctionResponse
	err := r.deps.WithSession(queryCtx, func(db Queryer, server ServerInfo) {
		var readErr error
		rows, readErr = f.readRows(queryCtx, sessionReader{
			db:           db,
			server:       server,
			everyBlocker: true,
		}, sortCol)
		if readErr != nil {
			failure = f.errorResponse(queryCtx, timeout, db, server, readErr)
		}
	})
	if err != nil {
		return timeout.serverInfoError(queryCtx, err)
	}
	if failure != nil {
		return failure
	}
	return runningQueriesResponse(rows, sortCol)
}

func (f *funcRunningQueries) readRows(
	ctx context.Context,
	reader sessionReader,
	sortCol runningQueriesColumn,
) ([]*sessionRow, error) {
	rows, err := reader.readSessions(ctx, true)
	if err != nil {
		return nil, err
	}
	tree, err := linkBlockingTree(ctx, rows)
	if err != nil {
		return nil, err
	}
	sortRunningQueries(rows, sortCol)
	rows, err = tree.limitRows(ctx, rows, runningQueriesLimit)
	if err != nil {
		return nil, err
	}
	if err := reader.readDetails(ctx, rows); err != nil {
		return nil, err
	}
	reader.nameAgentJobs(ctx, nil, rows)
	return rows, nil
}

func (f *funcRunningQueries) errorResponse(
	ctx context.Context,
	timeout functionTimeout,
	db Queryer,
	server ServerInfo,
	err error,
) *funcapi.FunctionResponse {
	if response := timeout.contextError(ctx, err); response != nil {
		return response
	}
	if isPermissionError(err) {
		return timeout.refusedResponse(ctx, db, server, server.serverStatePermission(), err)
	}
	return funcapi.ErrorResponse(500, "running queries query failed: %v", err)
}

// runningQueriesSortColumn returns the column of a sort option, or the default one.
func runningQueriesSortColumn(option string) runningQueriesColumn {
	var defaultCol runningQueriesColumn
	for _, col := range runningQueriesColumns {
		if col.sort == nil {
			continue
		}
		if col.sort.id == option {
			return col
		}
		if col.sort.isDefault {
			defaultCol = col
		}
	}
	return defaultCol
}

// sortRunningQueries orders rows by the column, highest first, then by the longest duration.
func sortRunningQueries(rows []*sessionRow, col runningQueriesColumn) {
	descending := func(a, b *sessionRow, value func(*sessionRow) (int64, bool)) int {
		aValue, aOK := value(a)
		bValue, bOK := value(b)
		switch {
		case aOK && bOK:
			return cmp.Compare(bValue, aValue)
		case aOK:
			return -1
		case bOK:
			return 1
		default:
			return 0
		}
	}
	slices.SortStableFunc(rows, func(a, b *sessionRow) int {
		return cmp.Or(
			descending(a, b, col.sort.value),
			descending(a, b, func(r *sessionRow) (int64, bool) { return int64(r.duration), r.hasDuration }),
			compareSessionRows(a, b),
		)
	})
}

func runningQueriesResponse(rows []*sessionRow, sortCol runningQueriesColumn) *funcapi.FunctionResponse {
	cols := slices.Clone(runningQueriesColumns)
	if !sortCol.sort.isDefault {
		// A tree keeps children under their parent, which would hide the order that was asked for.
		for i := range cols {
			cols[i].TreeParent = ""
		}
	}
	data := make([][]any, len(rows))
	for i, row := range rows {
		data[i] = make([]any, len(cols))
		for j, col := range cols {
			data[i][j] = col.value(row)
		}
	}
	return &funcapi.FunctionResponse{
		Status: 200,
		Help:   runningQueriesHelp,
		Columns: funcapi.Columns(cols, func(c runningQueriesColumn) funcapi.ColumnMeta {
			return c.ColumnMeta
		}).BuildColumns(),
		Data:              data,
		DefaultSortColumn: sortCol.Name,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
	}
}
