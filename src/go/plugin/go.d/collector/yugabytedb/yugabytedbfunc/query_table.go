// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const paramSort = "__sort"

// describeTimeout bounds tableView.describe. A response that has its rows does not wait longer for its texts.
const describeTimeout = 500 * time.Millisecond

// queryTable is the handler of a Function that shows the rows of one SQL query.
type queryTable struct {
	db *lazyDB

	function funcapi.FunctionConfig
	columns  []queryColumn
	// sql has a verb for the select list, a verb for the sort column, and the row limit as its argument.
	sql string
	// adapt makes the view fit the server. It is optional.
	adapt func(ctx context.Context, db *sql.DB, view tableView) (tableView, error)

	disabled bool
	timeout  time.Duration
	limit    int
}

// tableView is what one response shows: the rows of the query, the help and the parameters.
type tableView struct {
	query  string
	help   string
	params []funcapi.ParamConfig
	// describe reads from the server what the help and the parameters say. It runs after the rows are read and returns
	// the view as it is when the read fails. It is optional.
	describe func(ctx context.Context, db *sql.DB, view tableView) tableView
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*queryTable)(nil)

func (t *queryTable) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	if t.disabled {
		return nil, fmt.Errorf("%s function disabled in configuration", method)
	}
	return t.function.RequiredParams, nil
}

func (t *queryTable) Cleanup(context.Context) {}

func (t *queryTable) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if t.disabled {
		return funcapi.UnavailableResponse(method + " function has been disabled in configuration")
	}

	db, err := t.db.open(ctx)
	if err != nil {
		if errors.Is(err, ErrDSNNotSet) {
			return funcapi.ErrorResponse(400, "%s", err)
		}
		return funcapi.UnavailableResponse(err.Error())
	}

	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()

	sortColumn := resolveSortColumn(t.columns, params.Column(paramSort))
	view, rows, err := t.queryRows(ctx, db, sortColumn)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timed out")
		}
		if errors.Is(err, errNoStatementStatistics) {
			return funcapi.UnavailableResponse(err.Error())
		}
		return funcapi.InternalErrorResponse("query failed: %v", err)
	}

	columns := funcapi.Columns(t.columns, func(c queryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              view.help,
		Columns:           columns.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: sortColumn,
		RequiredParams:    view.params,
		ChartingConfig:    columns.BuildCharting(),
	}
}

func (t *queryTable) queryRows(ctx context.Context, db *sql.DB, sortColumn string) (tableView, [][]any, error) {
	view := tableView{
		query:  fmt.Sprintf(t.sql, selectList(t.columns), sortColumn),
		help:   t.function.Help,
		params: t.function.RequiredParams,
	}
	if t.adapt != nil {
		var err error
		if view, err = t.adapt(ctx, db, view); err != nil {
			return tableView{}, nil, err
		}
	}

	rows, err := db.QueryContext(ctx, view.query, t.limit)
	if err != nil {
		return tableView{}, nil, err
	}
	defer func() { _ = rows.Close() }()

	data, err := scanRows(rows, t.columns)
	if err != nil {
		return tableView{}, nil, err
	}
	if view.describe != nil {
		// All rows are read, so the connection is free.
		ctx, cancel := context.WithTimeout(ctx, describeTimeout)
		defer cancel()
		view = view.describe(ctx, db, view)
	}
	return view, data, nil
}

func selectList(columns []queryColumn) string {
	list := make([]string, 0, len(columns))
	for _, col := range columns {
		list = append(list, fmt.Sprintf("%s AS %s", col.sqlExpr, col.Name))
	}
	return strings.Join(list, ", ")
}
