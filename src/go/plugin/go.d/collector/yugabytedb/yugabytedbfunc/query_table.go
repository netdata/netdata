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

// queryTable is the handler of a Function that shows the rows of one SQL query.
type queryTable struct {
	db *lazyDB

	function funcapi.FunctionConfig
	columns  []queryColumn
	// sql has a verb for the select list, a verb for the sort column, and the row limit as its argument.
	sql string
	// adaptSQL makes the query fit the version of the server. It is optional.
	adaptSQL func(ctx context.Context, db *sql.DB, query string) (string, error)

	disabled bool
	timeout  time.Duration
	limit    int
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
	rows, err := t.queryRows(ctx, db, sortColumn)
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
		Help:              t.function.Help,
		Columns:           columns.BuildColumns(),
		Data:              rows,
		DefaultSortColumn: sortColumn,
		RequiredParams:    t.function.RequiredParams,
		ChartingConfig:    columns.BuildCharting(),
	}
}

func (t *queryTable) queryRows(ctx context.Context, db *sql.DB, sortColumn string) ([][]any, error) {
	query := fmt.Sprintf(t.sql, selectList(t.columns), sortColumn)
	if t.adaptSQL != nil {
		var err error
		if query, err = t.adaptSQL(ctx, db, query); err != nil {
			return nil, err
		}
	}

	rows, err := db.QueryContext(ctx, query, t.limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	return scanRows(rows, t.columns)
}

func selectList(columns []queryColumn) string {
	list := make([]string, 0, len(columns))
	for _, col := range columns {
		list = append(list, fmt.Sprintf("%s AS %s", col.sqlExpr, col.Name))
	}
	return strings.Join(list, ", ")
}
