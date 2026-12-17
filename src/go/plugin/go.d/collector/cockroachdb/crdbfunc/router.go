// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

var ErrDSNNotSet = errors.New("SQL DSN is not set")

// Deps opens the job's SQL pool on the first enabled query.
type Deps interface {
	OpenDB(context.Context) (*sql.DB, error)
}

type QueryConfig struct {
	Disabled bool
	Limit    int
	Timeout  time.Duration
}

type Config struct {
	TopQueries     QueryConfig
	RunningQueries QueryConfig
}

type Router struct {
	deps Deps
	cfg  Config
	mu   sync.Mutex
	db   *sql.DB
}

func NewRouter(deps Deps, cfg Config) *Router {
	return &Router{
		deps: deps,
		cfg:  cfg,
	}
}

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{topQueriesFunctionConfig(), runningQueriesFunctionConfig()}
}

func (r *Router) database(ctx context.Context) (*sql.DB, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db == nil {
		db, err := r.deps.OpenDB(ctx)
		if err != nil {
			return nil, err
		}
		r.db = db
	}
	return r.db, nil
}

func (r *Router) Cleanup(context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db != nil {
		_ = r.db.Close()
		r.db = nil
	}
}

type query struct {
	QueryConfig
	cols     []queryColumn
	sql      string
	function funcapi.FunctionConfig
}

func (r *Router) query(method string) query {
	switch method {
	case topQueriesMethodID:
		return query{
			QueryConfig: r.cfg.TopQueries,
			cols:        topQueriesColumns,
			sql:         topQueriesSQL,
			function:    topQueriesFunctionConfig(),
		}
	case runningQueriesMethodID:
		return query{
			QueryConfig: r.cfg.RunningQueries,
			cols:        runningQueriesColumns,
			sql:         runningQueriesSQL,
			function:    runningQueriesFunctionConfig(),
		}
	default:
		return query{}
	}
}

func (r *Router) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	q := r.query(method)
	if q.cols == nil {
		return nil, fmt.Errorf("unknown method: %s", method)
	}
	if q.Disabled {
		return nil, fmt.Errorf("%s function disabled in configuration", method)
	}
	return q.function.RequiredParams, nil
}

func (r *Router) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	q := r.query(method)
	if q.cols == nil {
		return funcapi.NotFoundResponse(method)
	}
	if q.Disabled {
		return funcapi.UnavailableResponse(method + " function has been disabled in configuration")
	}
	db, err := r.database(ctx)
	if err != nil {
		status := 503
		if errors.Is(err, ErrDSNNotSet) {
			status = 400
		}
		return funcapi.ErrorResponse(status, "%s", err)
	}

	cols := q.cols
	sortColumn := resolveSortColumn(cols, params.Column("__sort"))
	selectCols := make([]string, 0, len(cols))
	for _, col := range cols {
		selectCols = append(selectCols, fmt.Sprintf("%s AS %s", col.SelectExpr, col.Name))
	}
	queryCtx, cancel := context.WithTimeout(ctx, q.Timeout)
	defer cancel()
	rows, err := db.QueryContext(queryCtx, fmt.Sprintf(q.sql, strings.Join(selectCols, ", "), sortColumn), q.Limit)
	if err != nil {
		if errors.Is(queryCtx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timed out")
		}
		return funcapi.InternalErrorResponse("query failed: %v", err)
	}
	defer rows.Close()
	data, err := scanRows(rows, cols)
	if err != nil {
		return funcapi.InternalErrorResponse("%s", err)
	}

	cs := funcapi.Columns(cols, func(c queryColumn) funcapi.ColumnMeta { return c.ColumnMeta })
	response := &funcapi.FunctionResponse{
		Status:            200,
		Help:              q.function.Help,
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: sortColumn,
		RequiredParams:    q.function.RequiredParams,
	}
	if method == topQueriesMethodID {
		response.ChartingConfig = cs.BuildCharting()
	}
	return response
}

type queryColumn struct {
	funcapi.ColumnMeta
	SelectExpr  string
	sortOpt     bool
	sortLbl     string
	defaultSort bool
}

func (c queryColumn) IsSortOption() bool  { return c.sortOpt }
func (c queryColumn) SortLabel() string   { return c.sortLbl }
func (c queryColumn) IsDefaultSort() bool { return c.defaultSort }
func (c queryColumn) ColumnName() string  { return c.Name }
func (c queryColumn) SortColumn() string  { return "" }

// ORDER BY accepts only the names of declared sort options.
func resolveSortColumn(cols []queryColumn, requested string) string {
	var fallback string
	for _, col := range cols {
		if !col.sortOpt {
			continue
		}
		if col.Name == requested {
			return col.Name
		}
		if fallback == "" || col.defaultSort {
			fallback = col.Name
		}
	}
	return fallback
}

func scanRows(rows *sql.Rows, cols []queryColumn) ([][]any, error) {
	const maxQueryTextLength = 4096
	values := make([]any, len(cols))
	for i, col := range cols {
		switch col.Type {
		case funcapi.FieldTypeString:
			values[i] = new(sql.NullString)
		case funcapi.FieldTypeInteger:
			values[i] = new(sql.NullInt64)
		case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
			values[i] = new(sql.NullFloat64)
		default:
			values[i] = new(any)
		}
	}
	data := make([][]any, 0)
	for rows.Next() {
		if err := rows.Scan(values...); err != nil {
			return nil, fmt.Errorf("row scan failed: %w", err)
		}
		row := make([]any, len(cols))
		for i, v := range values {
			switch v := v.(type) {
			case *sql.NullString:
				s := v.String
				if cols[i].Name == "query" {
					s = strmutil.TruncateText(s, maxQueryTextLength)
				}
				row[i] = s
			case *sql.NullInt64:
				row[i] = v.Int64
			case *sql.NullFloat64:
				row[i] = v.Float64
			}
		}
		data = append(data, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("rows iteration error: %w", err)
	}
	return data, nil
}
