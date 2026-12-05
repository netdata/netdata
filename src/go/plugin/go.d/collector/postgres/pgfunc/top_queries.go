// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	topQueriesMethodID = "top-queries"
	maxQueryTextLength = 4096
	paramSort          = "__sort"
)

// statsViewCache holds the statistics view and its columns that Top Queries detected. Detection results live for the
// job runtime. The lock is never held across a query, so a request waiting for the pool keeps honoring its own
// deadline; concurrent first calls may probe twice.
type statsViewCache struct {
	mu      sync.RWMutex
	view    statsView                          // positive results only
	columns map[statsExtension]map[string]bool // view columns per detected extension
}

func newStatsViewCache() *statsViewCache {
	return &statsViewCache{columns: make(map[statsExtension]map[string]bool)}
}

// detectView detects the best installed query statistics extension in the DSN database, preferring
// pg_stat_monitor. A detected view is cached; a missing one is checked again on the next call.
func (c *statsViewCache) detectView(ctx context.Context, db queryer) (statsView, error) {
	c.mu.RLock()
	cached := c.view
	c.mu.RUnlock()
	if cached.found() {
		return cached, nil
	}

	var found statsView
	err := db.QueryRowContext(ctx, `SELECT extname, nspname FROM (`+preferredStatsProviderSQL+`) provider`).
		Scan(&found.name, &found.schema)
	if errors.Is(err, sql.ErrNoRows) {
		return statsView{}, nil
	}
	if err != nil {
		return statsView{}, fmt.Errorf("querying installed extensions: %w", err)
	}

	c.mu.Lock()
	c.view = found
	c.mu.Unlock()
	return found, nil
}

// statsViewGone reports whether a query failed because the detected view or one of its columns no longer
// exists, as after ALTER EXTENSION ... UPDATE renamed a column or DROP EXTENSION removed the view.
func statsViewGone(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == sqlStateUndefinedTable || pgErr.Code == sqlStateUndefinedColumn)
}

// detected returns the view and its columns that an earlier request detected, without querying.
func (c *statsViewCache) detected() (statsView, map[string]bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.view, c.columns[c.view.name]
}

// viewColumns returns the column names of the statistics view, querying them on first use.
func (c *statsViewCache) viewColumns(ctx context.Context, db queryer, src statsView) (map[string]bool, error) {
	c.mu.RLock()
	cols := c.columns[src.name]
	c.mu.RUnlock()
	if cols != nil {
		return cols, nil
	}

	const visibleColumns = `SELECT column_name FROM information_schema.columns
WHERE table_schema OPERATOR(pg_catalog.=) $1::pg_catalog.name AND table_name OPERATOR(pg_catalog.=) $2::pg_catalog.name`
	cols, err := readColumnNames(ctx, db, visibleColumns, src.schema, string(src.name))
	if err != nil {
		return nil, fmt.Errorf("querying %s columns: %w", src.name, err)
	}

	c.mu.Lock()
	c.columns[src.name] = cols
	c.mu.Unlock()
	return cols, nil
}

// forget drops the detected statistics view and its columns, so the next call detects them again.
func (c *statsViewCache) forget() {
	c.mu.Lock()
	c.view = statsView{}
	clear(c.columns)
	c.mu.Unlock()
}

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:           topQueriesMethodID,
		Name:         "Top Queries",
		UpdateEvery:  10,
		Help:         "Top SQL queries from pg_stat_statements",
		RequireCloud: true,
		RequiredParams: []funcapi.ParamConfig{
			{
				ID:         paramSort,
				Name:       "Filter By",
				Help:       "Select the primary sort column",
				Selection:  funcapi.ParamSelect,
				Options:    declaredSortOptions(),
				UniqueView: true,
			},
		},
	}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

// funcTopQueries handles the "top-queries" function for PostgreSQL.
type funcTopQueries struct {
	router *Router
	views  *statsViewCache
}

func newFuncTopQueries(r *Router) *funcTopQueries {
	return &funcTopQueries{router: r, views: newStatsViewCache()}
}

// MethodParams returns the sort options of the installed statistics view, detecting the view on first use within
// the request's deadline (router.MethodTimeout). When detection fails it returns nil, so the declared options apply:
// Handle detects again and reports why, at once when the deadline has passed.
func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.Functions.TopQueries.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	cols, err := availableColumns(f.views.detected())
	if err != nil {
		var ok bool
		if cols, ok = f.detectColumns(ctx); !ok {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				// The controller answers 504 with this error: name the option that sets the timeout.
				return nil, errors.New(f.router.cfg.topQueriesTimeout().String())
			}
			// The declared options apply; Handle detects the view again and reports why it cannot be used.
			return nil, nil
		}
	}
	sortParam, _ := f.topQueriesSortParam(cols)
	return []funcapi.ParamConfig{sortParam}, nil
}

// detectColumns detects the statistics view on a connection of its own and returns its Top Queries columns. It
// reports false when the view cannot be used; Handle detects it again and reports why.
func (f *funcTopQueries) detectColumns(ctx context.Context) ([]statementColumn, bool) {
	timeout := f.router.cfg.topQueriesTimeout()
	conn, _, resp := f.router.conn(ctx, timeout)
	if resp != nil {
		return nil, false
	}
	defer func() { _ = conn.Close() }()
	_, _, cols, resp := f.resolveColumns(ctx, conn, timeout)
	return cols, resp == nil
}

// resolveColumns detects the statistics view and returns it with its visible columns and its Top Queries columns,
// caching what it detects. When the view cannot be used it returns the response that reports why.
func (f *funcTopQueries) resolveColumns(
	ctx context.Context,
	db queryer,
	timeout functionTimeout,
) (statsView, map[string]bool, []statementColumn, *funcapi.FunctionResponse) {
	src, err := f.views.detectView(ctx, db)
	if err != nil {
		return statsView{}, nil, nil, timeout.queryError(ctx, err, "failed to detect query stats source")
	}
	if !src.found() {
		return statsView{}, nil, nil, noQueryStatsResponse()
	}

	view, err := f.views.viewColumns(ctx, db, src)
	if err != nil {
		return statsView{}, nil, nil, timeout.queryError(ctx, err, "failed to detect available columns")
	}
	cols, err := availableColumns(src, view)
	if err != nil {
		// The view is unreadable or gone. Detect it again on the next request, so that granting SELECT on it, or
		// installing the other extension, takes effect without restarting the job.
		f.views.forget()
		return statsView{}, nil, nil, funcapi.InternalErrorResponse("%v", err)
	}
	return src, view, cols, nil
}

// Handle implements funcapi.MethodHandler.
func (f *funcTopQueries) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if f.router.cfg.Functions.TopQueries.Disabled {
		return funcapi.UnavailableResponse("top-queries function has been disabled in configuration")
	}
	timeout := f.router.cfg.topQueriesTimeout()
	conn, _, resp := f.router.conn(ctx, timeout)
	if resp != nil {
		return resp
	}
	defer func() { _ = conn.Close() }()
	return f.collectTopQueries(ctx, conn, timeout, params.Column(paramSort))
}

// declaredSortOptions builds sort options from topQueriesColumns.
func declaredSortOptions() []funcapi.ParamOption {
	var opts []funcapi.ParamOption
	sortDir := funcapi.FieldSortDescending
	for _, col := range topQueriesColumns {
		if col.IsSortOption {
			opts = append(opts, funcapi.ParamOption{
				ID:      col.Name,
				Column:  col.Name,
				Name:    "Top queries by " + col.SortLabel,
				Default: col.IsDefaultSort,
				Sort:    &sortDir,
			})
		}
	}
	return opts
}

// collectTopQueries returns one row per statement identity from pg_stat_monitor or pg_stat_statements.
func (f *funcTopQueries) collectTopQueries(ctx context.Context, db queryer, timeout functionTimeout, sortColumn string) *funcapi.FunctionResponse {
	src, view, cols, resp := f.resolveColumns(ctx, db, timeout)
	if resp != nil {
		return resp
	}

	sortCol := resolveSortColumn(sortColumn, cols)
	if sortColumn != "" && sortCol != sortColumn {
		// The request was validated against the declared options because MethodParams could not detect the view.
		return funcapi.ErrorResponse(400, "parameter %q option %q is not supported by %s", paramSort, sortColumn, src.name)
	}
	query := rankStatementsSQL(statementsSQL(src, view, cols, identityKeys(view), ""), sortCol, f.router.cfg.topQueriesLimit())
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		if statsViewGone(err) {
			f.views.forget()
		}
		return timeout.queryError(ctx, err, "query failed")
	}
	defer func() { _ = rows.Close() }()

	data, err := scanTopQueriesRows(rows, cols)
	if err != nil {
		return timeout.queryError(ctx, err, "query failed")
	}
	if err := rows.Err(); err != nil {
		return timeout.queryError(ctx, err, "rows iteration error")
	}

	sortParam, _ := f.topQueriesSortParam(cols)
	cs := topQueriesColumnSet(decorateTopQueriesColumns(cols))

	helpMsg := "Top SQL queries from pg_stat_statements"
	if src.name == extPgStatMonitor {
		helpMsg = "Top SQL queries from pg_stat_monitor (includes application, client IP, CPU time, and error info)"
	}

	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              helpMsg,
		Columns:           cs.BuildColumns(),
		Data:              data,
		DefaultSortColumn: resolveSortColumn("", cols),
		RequiredParams:    []funcapi.ParamConfig{sortParam},
		ChartingConfig:    cs.BuildCharting(),
	}
}

// resolveSortColumn returns the requested sort option when available, else the default one.
func resolveSortColumn(requested string, cols []statementColumn) string {
	var fallback string
	for _, col := range cols {
		if !col.IsSortOption {
			continue
		}
		if col.Name == requested {
			return col.Name
		}
		if fallback == "" || col.IsDefaultSort {
			fallback = col.Name
		}
	}
	return fallback
}

// scanTopQueriesRows scans rows into the data array based on column types.
// Uses sql.Null* types to handle NULL values safely.
func scanTopQueriesRows(rows sqlquery.RowScanner, cols []statementColumn) ([][]any, error) {
	specs := make([]sqlquery.ScanColumnSpec, len(cols))
	for i, col := range cols {
		specs[i] = topQueriesScanSpec(col)
	}

	data, err := sqlquery.ScanTypedRows(rows, specs)
	if err != nil {
		return nil, fmt.Errorf("row scan failed: %v", err)
	}
	return data, nil
}

func topQueriesScanSpec(col statementColumn) sqlquery.ScanColumnSpec {
	spec := sqlquery.ScanColumnSpec{}
	switch col.Type {
	case funcapi.FieldTypeString:
		spec.Type = sqlquery.ScanValueString
		if col.Name == "query" {
			spec.Transform = func(v any) any {
				s, _ := v.(string)
				return strmutil.TruncateText(s, maxQueryTextLength)
			}
		}
	case funcapi.FieldTypeInteger:
		spec.Type = sqlquery.ScanValueInteger
	case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		spec.Type = sqlquery.ScanValueFloat
	default:
		spec.Type = sqlquery.ScanValueString
	}
	return spec
}

// buildDynamicSortOptions builds sort options from available columns.
// Returns only sort options for columns that actually exist in the database.
func (f *funcTopQueries) buildDynamicSortOptions(cols []statementColumn) []funcapi.ParamOption {
	var sortOpts []funcapi.ParamOption
	seen := make(map[string]bool)
	sortDir := funcapi.FieldSortDescending

	for _, col := range cols {
		if col.IsSortOption && !seen[col.Name] {
			seen[col.Name] = true
			sortOpts = append(sortOpts, funcapi.ParamOption{
				ID:      col.Name,
				Column:  col.Name,
				Name:    col.SortLabel,
				Default: col.IsDefaultSort,
				Sort:    &sortDir,
			})
		}
	}
	return sortOpts
}

func (f *funcTopQueries) topQueriesSortParam(queryCols []statementColumn) (funcapi.ParamConfig, []funcapi.ParamOption) {
	sortOptions := f.buildDynamicSortOptions(queryCols)
	sortParam := funcapi.ParamConfig{
		ID:         paramSort,
		Name:       "Filter By",
		Help:       "Select the primary sort column",
		Selection:  funcapi.ParamSelect,
		Options:    sortOptions,
		UniqueView: true,
	}
	return sortParam, sortOptions
}

// Cleanup implements funcapi.MethodHandler.
func (f *funcTopQueries) Cleanup(ctx context.Context) {}
