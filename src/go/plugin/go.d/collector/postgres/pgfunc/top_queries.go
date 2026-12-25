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

const topQueriesMethodID = "top-queries"

// statsViewCache holds the statistics view and its columns that the last Top Queries request detected, so that
// MethodParams can list the sort options without querying. Every data request detects both again, as Query Plan does,
// so a Row ID carries the statement identity Query Plan reads from the same view after a grant, an extension update or
// the installation of the other extension. The lock is never held across a query.
type statsViewCache struct {
	mu      sync.RWMutex
	view    statsView
	columns map[string]bool
}

// detected returns the view and its columns that the last request detected, without querying.
func (c *statsViewCache) detected() (statsView, map[string]bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.view, c.columns
}

func (c *statsViewCache) store(view statsView, columns map[string]bool) {
	c.mu.Lock()
	c.view, c.columns = view, columns
	c.mu.Unlock()
}

// forget drops the detected statistics view and its columns, so that MethodParams detects them again.
func (c *statsViewCache) forget() {
	c.store(statsView{}, nil)
}

// detectStatsView detects the best installed query statistics extension in the DSN database, preferring
// pg_stat_monitor. It returns a zero statsView when neither is installed.
func detectStatsView(ctx context.Context, db queryer) (statsView, error) {
	var found statsView
	err := db.QueryRowContext(ctx, `SELECT extname, nspname, untrusted_owner FROM (`+preferredStatsProviderSQL+`) provider`).
		Scan(&found.name, &found.schema, &found.untrustedOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return statsView{}, nil
	}
	if err != nil {
		return statsView{}, fmt.Errorf("querying installed extensions: %w", err)
	}
	return found, nil
}

// statsViewGone reports whether a query failed because the detected view or one of its columns no longer
// exists, as after ALTER EXTENSION ... UPDATE renamed a column or DROP EXTENSION removed the view.
func statsViewGone(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == sqlStateUndefinedTable || pgErr.Code == sqlStateUndefinedColumn)
}

// readViewColumns returns the column names of the statistics view that information_schema lists for the role.
func readViewColumns(ctx context.Context, db queryer, src statsView) (map[string]bool, error) {
	const visibleColumns = `SELECT column_name FROM information_schema.columns
WHERE table_schema OPERATOR(pg_catalog.=) $1::pg_catalog.name AND table_name OPERATOR(pg_catalog.=) $2::pg_catalog.name`
	viewCols, err := readColumnNames(ctx, db, visibleColumns, src.schema, string(src.name))
	if err != nil {
		return nil, fmt.Errorf("querying %s columns: %w", src.name, err)
	}
	return viewCols, nil
}

func topQueriesFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           "Top SQL queries from pg_stat_statements",
		RequireCloud:   true,
		RequiredParams: []funcapi.ParamConfig{declaredSortParam()},
	}
}

// declaredSortParam returns the sort options of every Top Queries column, which apply until the statistics view is
// detected.
func declaredSortParam() funcapi.ParamConfig {
	param := funcapi.BuildSortParam(topQueriesColumns)
	for i := range param.Options {
		param.Options[i].Name = "Top queries by " + param.Options[i].Name
	}
	return param
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcTopQueries)(nil)

// funcTopQueries handles the "top-queries" function for PostgreSQL.
type funcTopQueries struct {
	router *Router
	views  statsViewCache
}

func newFuncTopQueries(r *Router) *funcTopQueries {
	return &funcTopQueries{router: r}
}

// MethodParams returns the sort options of the statistics view the last request detected, detecting the view within
// the request's deadline (router.MethodTimeout) when no request has. When detection fails it returns nil, so the
// declared options apply and Handle detects again and reports why. When the deadline has passed, it returns the
// timeout description, which the controller reports as 504.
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
	return []funcapi.ParamConfig{funcapi.BuildSortParam(cols)}, nil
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
// keeping what it detects for MethodParams. When the view cannot be used it returns the response that reports why.
func (f *funcTopQueries) resolveColumns(
	ctx context.Context,
	db queryer,
	timeout functionTimeout,
) (statsView, map[string]bool, []statementColumn, *funcapi.FunctionResponse) {
	src, err := detectStatsView(ctx, db)
	if err != nil {
		return statsView{}, nil, nil, timeout.queryError(ctx, err, "failed to detect query stats source")
	}
	if !src.found() {
		f.views.forget()
		return statsView{}, nil, nil, noQueryStatsResponse()
	}
	if resp := src.refusal(); resp != nil {
		f.views.forget()
		return statsView{}, nil, nil, resp
	}

	viewCols, err := readViewColumns(ctx, db, src)
	if err != nil {
		return statsView{}, nil, nil, timeout.queryError(ctx, err, "failed to detect available columns")
	}
	cols, err := availableColumns(src, viewCols)
	if err != nil {
		f.views.forget()
		return statsView{}, nil, nil, funcapi.InternalErrorResponse("%v", err)
	}
	f.views.store(src, viewCols)
	return src, viewCols, cols, nil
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

// collectTopQueries returns one row per statement identity from pg_stat_monitor or pg_stat_statements.
func (f *funcTopQueries) collectTopQueries(ctx context.Context, db queryer, timeout functionTimeout, sortColumn string) *funcapi.FunctionResponse {
	src, viewCols, cols, resp := f.resolveColumns(ctx, db, timeout)
	if resp != nil {
		return resp
	}

	sortCol := resolveSortColumn(sortColumn, cols).Name
	if sortColumn != "" && sortCol != sortColumn {
		// The request was validated against the declared options because MethodParams could not detect the view.
		return funcapi.ErrorResponse(400, "parameter %q option %q is not supported by %s", paramSort, sortColumn, src.name)
	}
	query := rankStatementsSQL(statementsSQL(src, viewCols, cols, identityKeys(viewCols), ""), sortCol, f.router.cfg.topQueriesLimit())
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
		DefaultSortColumn: resolveSortColumn("", cols).Name,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
		RowLinks:          f.rowLinks(),
		ChartingConfig:    cs.BuildCharting(),
	}
}

// rowLinks offers the row's statement in Query Plan, whose statement choices are the Row IDs, while the job's Query
// Plan is enabled.
func (f *funcTopQueries) rowLinks() []funcapi.RowLink {
	if f.router.cfg.Functions.QueryPlan.Disabled {
		return nil
	}
	return []funcapi.RowLink{{
		Name:     "Query Plan",
		Help:     "Show the plan of this statement",
		Function: queryPlanFunction,
		Selections: []funcapi.RowLinkSelection{
			{Param: funcapi.JobParamID, Selection: funcapi.JobParamID},
			{Param: paramStatement, Column: "rowId"},
		},
	}}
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
		switch col.Name {
		case "query":
			spec.Transform = func(v any) any {
				s, _ := v.(string)
				return strmutil.TruncateText(s, maxQueryTextLength)
			}
		case "rowId":
			// The response carries the Query Plan statement choice; SQL keeps matching the raw Row ID.
			spec.Transform = func(v any) any {
				s, _ := v.(string)
				return statementOptionID(s)
			}
		}
	case funcapi.FieldTypeInteger, funcapi.FieldTypeTimestamp:
		spec.Type = sqlquery.ScanValueInteger
	case funcapi.FieldTypeFloat, funcapi.FieldTypeDuration:
		spec.Type = sqlquery.ScanValueFloat
	default:
		spec.Type = sqlquery.ScanValueString
	}
	return spec
}

// Cleanup implements funcapi.MethodHandler.
func (f *funcTopQueries) Cleanup(ctx context.Context) {}
