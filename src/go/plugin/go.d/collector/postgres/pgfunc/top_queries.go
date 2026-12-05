// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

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

// queryStatsSource detects the best installed query statistics extension in the DSN database, preferring
// pg_stat_monitor. A detected source is cached; a missing one is checked again on the next call.
func (r *Router) queryStatsSource(ctx context.Context, db Queryer) (queryStatsSource, error) {
	r.mu.RLock()
	cached := r.statsSource
	r.mu.RUnlock()
	if cached.found() {
		return cached, nil
	}

	var found queryStatsSource
	err := db.QueryRowContext(ctx, `SELECT extname, nspname FROM (`+preferredStatsProviderSQL+`) provider`).
		Scan(&found.name, &found.schema)
	if errors.Is(err, sql.ErrNoRows) {
		return queryStatsSource{}, nil
	}
	if err != nil {
		return queryStatsSource{}, fmt.Errorf("querying installed extensions: %w", err)
	}

	r.mu.Lock()
	r.statsSource = found
	r.mu.Unlock()
	return found, nil
}

// detectionOutdated reports whether a query failed because the detected view or one of its columns no longer
// exists, as after ALTER EXTENSION ... UPDATE renamed a column or DROP EXTENSION removed the view.
func detectionOutdated(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == sqlStateUndefinedTable || pgErr.Code == sqlStateUndefinedColumn)
}

// detectedQueryStats returns the source and the view columns that an earlier request detected, without querying.
func (r *Router) detectedQueryStats() (queryStatsSource, map[string]bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.statsSource, r.statsColumns[r.statsSource.name]
}

// queryStatsColumns returns the column names of the source view, querying them on first use.
func (r *Router) queryStatsColumns(ctx context.Context, db Queryer, src queryStatsSource) (map[string]bool, error) {
	r.mu.RLock()
	cols := r.statsColumns[src.name]
	r.mu.RUnlock()
	if cols != nil {
		return cols, nil
	}

	const visibleColumns = `SELECT column_name FROM information_schema.columns
WHERE table_schema OPERATOR(pg_catalog.=) $1::pg_catalog.name AND table_name OPERATOR(pg_catalog.=) $2::pg_catalog.name`
	cols, err := readColumnNames(ctx, db, visibleColumns, src.schema, string(src.name))
	if err != nil {
		return nil, fmt.Errorf("querying %s columns: %w", src.name, err)
	}

	r.mu.Lock()
	r.statsColumns[src.name] = cols
	r.mu.Unlock()
	return cols, nil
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
				Options:    buildPgSortOptions(),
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
}

func newFuncTopQueries(r *Router) *funcTopQueries {
	return &funcTopQueries{router: r}
}

// MethodParams returns the sort options of the installed statistics view, detecting the view on first use within
// the request's deadline (router.MethodTimeout). When detection fails it returns nil, so the declared options apply:
// Handle detects again and reports why, at once when the deadline has passed.
func (f *funcTopQueries) MethodParams(ctx context.Context, _ string) ([]funcapi.ParamConfig, error) {
	if f.router.cfg.Functions.TopQueries.Disabled {
		return nil, fmt.Errorf("top-queries function disabled in configuration")
	}
	cols, err := availableTopQueriesColumns(f.router.detectedQueryStats())
	if err != nil {
		if cols, err = f.detectColumns(ctx); err != nil {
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

// detectColumns detects the statistics view and returns its Top Queries columns, caching what it detects.
func (f *funcTopQueries) detectColumns(ctx context.Context) ([]pgColumn, error) {
	conn, _, resp := f.router.conn(ctx, f.router.cfg.topQueriesTimeout())
	if resp != nil {
		return nil, errors.New(resp.Message)
	}
	defer func() { _ = conn.Close() }()
	src, err := f.router.queryStatsSource(ctx, conn)
	if err != nil {
		return nil, err
	}
	if !src.found() {
		return nil, errors.New("no query statistics extension is installed")
	}
	view, err := f.router.queryStatsColumns(ctx, conn, src)
	if err != nil {
		return nil, err
	}
	cols, err := availableTopQueriesColumns(src, view)
	if err != nil {
		// As in Handle: detect the view again next time, so that granting SELECT on it takes effect at once.
		f.router.forgetQueryStats()
	}
	return cols, err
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

// buildPgSortOptions builds sort options from pgAllColumns.
func buildPgSortOptions() []funcapi.ParamOption {
	var opts []funcapi.ParamOption
	sortDir := funcapi.FieldSortDescending
	for _, col := range pgAllColumns {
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
func (f *funcTopQueries) collectTopQueries(ctx context.Context, db Queryer, timeout functionTimeout, sortColumn string) *funcapi.FunctionResponse {
	src, err := f.router.queryStatsSource(ctx, db)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to detect query stats source")
	}
	if !src.found() {
		return noQueryStatsResponse()
	}

	view, err := f.router.queryStatsColumns(ctx, db, src)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to detect available columns")
	}
	cols, err := availableTopQueriesColumns(src, view)
	if err != nil {
		// The view is unreadable or gone. Detect it again on the next request, so that granting SELECT on it, or
		// installing the other extension, takes effect without restarting the job.
		f.router.forgetQueryStats()
		return funcapi.InternalErrorResponse("%v", err)
	}

	sortCol := resolveSortColumn(sortColumn, cols)
	if sortColumn != "" && sortCol != sortColumn {
		// The request was validated against the declared options because MethodParams could not detect the view.
		return funcapi.ErrorResponse(400, "parameter %q option %q is not supported by %s", paramSort, sortColumn, src.name)
	}
	query := rankStatementsSQL(statementsSQL(src, view, cols, identityKeys(view), ""), sortCol, f.router.cfg.topQueriesLimit())
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		if detectionOutdated(err) {
			f.router.forgetQueryStats()
		}
		return timeout.queryError(ctx, err, "query failed")
	}
	defer func() { _ = rows.Close() }()

	data, err := f.scanDynamicRows(rows, cols)
	if err != nil {
		return timeout.queryError(ctx, err, "query failed")
	}
	if err := rows.Err(); err != nil {
		return timeout.queryError(ctx, err, "rows iteration error")
	}

	sortParam, _ := f.topQueriesSortParam(cols)
	cs := pgColumnSet(decoratePgColumns(cols))

	helpMsg := "Top SQL queries from pg_stat_statements"
	if src.name == queryStatsSourcePgStatMonitor {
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

// noQueryStatsResponse says how to install a query statistics extension.
func noQueryStatsResponse() *funcapi.FunctionResponse {
	return funcapi.UnavailableResponse("No query statistics extension is installed in this database. " +
		"Choose pg_stat_monitor (recommended) or pg_stat_statements. Check SHOW shared_preload_libraries. " +
		"If the chosen library is missing, append it to the existing list in the server configuration and restart PostgreSQL. " +
		"Then connect to this database and run CREATE EXTENSION pg_stat_monitor or CREATE EXTENSION pg_stat_statements for the chosen library.")
}

// resolveSortColumn returns the requested sort option when available, else the default one.
func resolveSortColumn(requested string, cols []pgColumn) string {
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

// scanDynamicRows scans rows into the data array based on column types.
// Uses sql.Null* types to handle NULL values safely.
func (f *funcTopQueries) scanDynamicRows(rows dbRows, cols []pgColumn) ([][]any, error) {
	specs := make([]sqlquery.ScanColumnSpec, len(cols))
	for i, col := range cols {
		specs[i] = pgTopQueriesScanSpec(col)
	}

	data, err := sqlquery.ScanTypedRows(rows, specs)
	if err != nil {
		return nil, fmt.Errorf("row scan failed: %v", err)
	}
	return data, nil
}

func pgTopQueriesScanSpec(col pgColumn) sqlquery.ScanColumnSpec {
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
func (f *funcTopQueries) buildDynamicSortOptions(cols []pgColumn) []funcapi.ParamOption {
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

func (f *funcTopQueries) topQueriesSortParam(queryCols []pgColumn) (funcapi.ParamConfig, []funcapi.ParamOption) {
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

// dbRows interface for testing
type dbRows interface {
	Next() bool
	Scan(dest ...any) error
	Err() error
}

// forgetQueryStats drops the detected query statistics source and its view columns, so the next call detects them
// again.
func (r *Router) forgetQueryStats() {
	r.mu.Lock()
	r.statsSource = queryStatsSource{}
	clear(r.statsColumns)
	r.mu.Unlock()
}
