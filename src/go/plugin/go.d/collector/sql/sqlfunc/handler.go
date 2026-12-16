// SPDX-License-Identifier: GPL-3.0-or-later

// Package sqlfunc serves the Functions that a SQL job defines in its configuration.
package sqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Deps keeps connection ownership and shutdown coordination in the SQL job.
type Deps interface {
	AcquireDB() (db *sql.DB, shutdown context.Context, release func())
	Warningf(format string, args ...any)
}

// methodIDSeparator joins the job name and the Function ID, as in "postgres_prod:slow-queries".
const methodIDSeparator = ":"

// Methods describes the Functions of one job.
func Methods(jobName string, functions []Config) []funcapi.FunctionConfig {
	methods := make([]funcapi.FunctionConfig, 0, len(functions))
	for _, fn := range functions {
		methods = append(methods, funcapi.FunctionConfig{
			ID:           jobName + methodIDSeparator + fn.ID,
			Name:         fn.displayName(),
			Help:         fn.help(),
			UpdateEvery:  10,
			RequireCloud: true,
		})
	}
	return methods
}

type handler struct {
	deps      Deps
	functions []Config
	timeout   time.Duration
}

// New returns the handler of one job. The timeout applies to Functions that do not set one.
func New(deps Deps, functions []Config, timeout time.Duration) funcapi.MethodHandler {
	return &handler{
		deps:      deps,
		functions: functions,
		timeout:   timeout,
	}
}

// Cleanup has nothing to release: the job owns the connection.
func (h *handler) Cleanup(context.Context) {}

func (h *handler) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (h *handler) Handle(ctx context.Context, method string, _ funcapi.ResolvedParams) *funcapi.FunctionResponse {
	db, shutdown, release := h.deps.AcquireDB()
	defer release()

	if shutdown.Err() != nil {
		return funcapi.ErrorResponse(503, "collector is shutting down")
	}
	if db == nil {
		return funcapi.ErrorResponse(503, "database connection not initialized")
	}

	id := method[strings.LastIndex(method, methodIDSeparator)+1:]
	i := slices.IndexFunc(h.functions, func(fn Config) bool { return fn.ID == id })
	if i < 0 {
		return funcapi.ErrorResponse(404, "unknown function: %s", id)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(shutdown, cancel)
	defer stop()

	return h.runFunction(ctx, db, h.functions[i])
}

func (h *handler) runFunction(ctx context.Context, db *sql.DB, fn Config) *funcapi.FunctionResponse {
	timeout := fn.timeout(h.timeout)
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	rows, err := db.QueryContext(ctx, fn.Query)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timeout after %v", timeout)
		}
		return funcapi.ErrorResponse(500, "query failed: %v", err)
	}
	defer func() { _ = rows.Close() }()

	columns, err := rows.ColumnTypes()
	if err != nil {
		return funcapi.ErrorResponse(500, "failed to get column types: %v", err)
	}

	data, err := h.readRows(rows, len(columns), fn.limit())
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return funcapi.ErrorResponse(504, "query timeout during iteration")
		}
		return funcapi.ErrorResponse(500, "row iteration failed: %v", err)
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              fn.Description,
		Columns:           buildColumns(columns, fn),
		Data:              data,
		DefaultSortColumn: h.defaultSortColumn(columns, fn),
	}
}

// readRows reads up to limit rows. It skips a row that cannot be read, and never asks for the
// row after the limit: a failure or a delay there would cost the complete table.
func (h *handler) readRows(rows *sql.Rows, columns, limit int) ([][]any, error) {
	data := make([][]any, 0, limit)
	for len(data) < limit && rows.Next() {
		row, err := readRow(rows, columns)
		if err != nil {
			h.deps.Warningf("scan row failed: %v", err)
			continue
		}
		data = append(data, row)
	}
	return data, rows.Err()
}

func readRow(rows *sql.Rows, columns int) ([]any, error) {
	values := make([]any, columns)
	dest := make([]any, columns)
	for i := range values {
		dest[i] = &values[i]
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, err
	}
	for i, value := range values {
		values[i] = normalizeValue(value)
	}
	return values, nil
}

func (h *handler) defaultSortColumn(columns []*sql.ColumnType, fn Config) string {
	if fn.DefaultSort == "" {
		return ""
	}
	if !slices.ContainsFunc(columns, func(c *sql.ColumnType) bool { return c.Name() == fn.DefaultSort }) {
		h.deps.Warningf("function %q: default_sort column %q not in query results", fn.ID, fn.DefaultSort)
		return ""
	}
	return fn.DefaultSort
}
