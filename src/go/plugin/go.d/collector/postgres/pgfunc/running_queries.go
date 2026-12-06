// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const runningQueriesMethodID = "running-queries"

const (
	runningQueriesSourceHelp = "Currently executing queries from pg_stat_activity"
	runningQueriesHelp       = runningQueriesSourceHelp + ". WARNING: Query text may contain unmasked literals (potential PII)."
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

// runningQueriesColumn defines metadata for a pg_stat_activity column.
type runningQueriesColumn struct {
	funcapi.ColumnMeta

	// sqlExpr is the database column expression
	sqlExpr string
	// sortOpt indicates whether this column appears in the sort dropdown
	sortOpt bool
	// sortLbl is the label shown in the sort dropdown
	sortLbl string
	// defaultSort indicates whether this is the default sort column
	defaultSort bool
	// minVersion is the minimum PostgreSQL version (0 means all versions)
	minVersion int
}

// funcapi.SortableColumn interface implementation.
func (c runningQueriesColumn) IsSortOption() bool  { return c.sortOpt }
func (c runningQueriesColumn) SortLabel() string   { return c.sortLbl }
func (c runningQueriesColumn) IsDefaultSort() bool { return c.defaultSort }
func (c runningQueriesColumn) ColumnName() string  { return c.Name }
func (c runningQueriesColumn) SortColumn() string  { return "" }

// runningQueriesColumns defines ALL columns from pg_stat_activity.
// Order matters - this determines column display order. Visible columns first, then hidden.
var runningQueriesColumns = []runningQueriesColumn{
	// === VISIBLE COLUMNS (most important first) ===

	// Key metrics
	{ColumnMeta: funcapi.ColumnMeta{Name: "durationMs", Tooltip: "Duration", Type: funcapi.FieldTypeDuration, Units: "milliseconds", Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDuration, DecimalPoints: 2, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMax}, sqlExpr: "(EXTRACT(EPOCH FROM (CURRENT_TIMESTAMP - query_start)) * 1000)::float8", sortOpt: true, sortLbl: "Query Duration", defaultSort: true},
	{ColumnMeta: funcapi.ColumnMeta{Name: "query", Tooltip: "Query", Type: funcapi.FieldTypeString, Visible: true, Sortable: false, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sticky: true, FullWidth: true, Wrap: true, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "query"},

	// Context: who/where
	{ColumnMeta: funcapi.ColumnMeta{Name: "datname", Tooltip: "Database", Type: funcapi.FieldTypeString, Visible: true, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "datname"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "usename", Tooltip: "User", Type: funcapi.FieldTypeString, Visible: true, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "usename"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "applicationName", Tooltip: "Application Name", Type: funcapi.FieldTypeString, Visible: true, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "application_name"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "clientAddr", Tooltip: "Client Address", Type: funcapi.FieldTypeString, Visible: true, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "client_addr::text"},

	// Status
	{ColumnMeta: funcapi.ColumnMeta{Name: "waitEvent", Tooltip: "Wait Event", Type: funcapi.FieldTypeString, Visible: true, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "wait_event"},

	// Process ID (useful for pg_terminate_backend)
	{ColumnMeta: funcapi.ColumnMeta{Name: "pid", Tooltip: "PID", Type: funcapi.FieldTypeInteger, Visible: true, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, UniqueKey: true, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "pid"},

	// === HIDDEN COLUMNS ===

	// Additional status info
	{ColumnMeta: funcapi.ColumnMeta{Name: "waitEventType", Tooltip: "Wait Event Type", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "wait_event_type"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "state", Tooltip: "State", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount, Visualization: funcapi.FieldVisualPill}, sqlExpr: "state"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "backendType", Tooltip: "Backend Type", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "backend_type", minVersion: pgVersion10},

	// Timestamps
	{ColumnMeta: funcapi.ColumnMeta{Name: "queryStart", Tooltip: "Query Start", Type: funcapi.FieldTypeTimestamp, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDatetime, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMax}, sqlExpr: "query_start", sortOpt: true, sortLbl: "Query Start Time"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "xactStart", Tooltip: "Transaction Start", Type: funcapi.FieldTypeTimestamp, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDatetime, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMax}, sqlExpr: "xact_start"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "backendStart", Tooltip: "Backend Start", Type: funcapi.FieldTypeTimestamp, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDatetime, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMax}, sqlExpr: "backend_start"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "stateChange", Tooltip: "State Change", Type: funcapi.FieldTypeTimestamp, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformDatetime, Sort: funcapi.FieldSortDescending, Summary: funcapi.FieldSummaryMax}, sqlExpr: "state_change"},

	// Query identification
	{ColumnMeta: funcapi.ColumnMeta{Name: "queryId", Tooltip: "Query ID", Type: funcapi.FieldTypeString, Visible: false, Sortable: false, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "query_id::text", minVersion: pgVersion14},

	// Session IDs
	{ColumnMeta: funcapi.ColumnMeta{Name: "leaderPid", Tooltip: "Leader PID", Type: funcapi.FieldTypeInteger, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "leader_pid", minVersion: pgVersion13},
	{ColumnMeta: funcapi.ColumnMeta{Name: "datid", Tooltip: "Database ID", Type: funcapi.FieldTypeInteger, Visible: false, Sortable: false, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "datid"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "usesysid", Tooltip: "User ID", Type: funcapi.FieldTypeInteger, Visible: false, Sortable: false, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "usesysid"},

	// Client details
	{ColumnMeta: funcapi.ColumnMeta{Name: "clientHostname", Tooltip: "Client Hostname", Type: funcapi.FieldTypeString, Visible: false, Sortable: true, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "client_hostname"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "clientPort", Tooltip: "Client Port", Type: funcapi.FieldTypeInteger, Visible: false, Sortable: true, Filter: funcapi.FieldFilterRange, Transform: funcapi.FieldTransformNumber, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "client_port"},

	// Transaction IDs
	{ColumnMeta: funcapi.ColumnMeta{Name: "backendXid", Tooltip: "Backend XID", Type: funcapi.FieldTypeString, Visible: false, Sortable: false, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "backend_xid::text"},
	{ColumnMeta: funcapi.ColumnMeta{Name: "backendXmin", Tooltip: "Backend xmin", Type: funcapi.FieldTypeString, Visible: false, Sortable: false, Filter: funcapi.FieldFilterMultiselect, Transform: funcapi.FieldTransformNone, Sort: funcapi.FieldSortAscending, Summary: funcapi.FieldSummaryCount}, sqlExpr: "backend_xmin::text"},
}

// funcRunningQueries handles the running-queries function.
type funcRunningQueries struct {
	router *Router

	// The server version lives for the job runtime. The lock is never held across a query, so a request
	// waiting for the pool keeps honoring its own deadline; concurrent first calls may read it twice.
	mu            sync.RWMutex
	serverVersion int // 0 until read
}

func newFuncRunningQueries(r *Router) *funcRunningQueries {
	return &funcRunningQueries{router: r}
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcRunningQueries)(nil)

// MethodParams returns the sort options, which do not depend on the server version.
func (f *funcRunningQueries) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return []funcapi.ParamConfig{funcapi.BuildSortParam(runningQueriesColumns)}, nil
}

func (f *funcRunningQueries) Cleanup(context.Context) {}

func (f *funcRunningQueries) Handle(ctx context.Context, _ string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	timeout := f.router.cfg.jobTimeout()
	conn, _, resp := f.router.conn(ctx, timeout)
	if resp != nil {
		return resp
	}
	defer func() { _ = conn.Close() }()

	version, err := f.version(ctx, conn)
	if err != nil {
		return timeout.queryError(ctx, err, "running queries query failed")
	}

	cols := runningQueriesColumnsForVersion(version)
	sortCol := resolveSortColumn(params.Column(paramSort), cols)
	query := runningQueriesSQL(cols, sortCol)

	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return timeout.queryError(ctx, err, "running queries query failed")
	}
	defer func() { _ = rows.Close() }()

	data, err := scanRunningQueriesRows(rows, cols)
	if err != nil {
		return timeout.queryError(ctx, err, "running queries query failed")
	}

	resp = &funcapi.FunctionResponse{
		Status:            200,
		Help:              runningQueriesHelp,
		Columns:           runningQueriesColumnSet(cols).BuildColumns(),
		Data:              data,
		DefaultSortColumn: sortCol.Name,
		RequiredParams:    []funcapi.ParamConfig{funcapi.BuildSortParam(cols)},
	}
	if len(data) == 0 {
		resp.Message = "No active queries found."
		resp.Help = runningQueriesSourceHelp
		resp.Data = [][]any{}
	}
	return resp
}

// version returns the server version number (for example 170002), querying it on first use.
func (f *funcRunningQueries) version(ctx context.Context, db queryer) (int, error) {
	f.mu.RLock()
	v := f.serverVersion
	f.mu.RUnlock()
	if v != 0 {
		return v, nil
	}

	v, err := readServerVersion(ctx, db)
	if err != nil {
		return 0, err
	}

	f.mu.Lock()
	f.serverVersion = v
	f.mu.Unlock()
	return v, nil
}

const serverVersionSQL = "SHOW server_version_num"

func readServerVersion(ctx context.Context, db queryer) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, serverVersionSQL).Scan(&version)
	return version, err
}

func runningQueriesColumnsForVersion(version int) []runningQueriesColumn {
	var cols []runningQueriesColumn
	for _, col := range runningQueriesColumns {
		if col.minVersion == 0 || version >= col.minVersion {
			cols = append(cols, col)
		}
	}
	return cols
}

func runningQueriesColumnSet(cols []runningQueriesColumn) funcapi.ColumnSet[runningQueriesColumn] {
	return funcapi.Columns(cols, func(c runningQueriesColumn) funcapi.ColumnMeta { return c.ColumnMeta })
}

func runningQueriesSelectClause(cols []runningQueriesColumn) string {
	var parts []string
	for _, col := range cols {
		parts = append(parts, col.sqlExpr)
	}
	return strings.Join(parts, ", ")
}

func runningQueriesSQL(cols []runningQueriesColumn, sortCol runningQueriesColumn) string {
	return fmt.Sprintf(`
SELECT %s
FROM pg_stat_activity
WHERE state = 'active'
  AND pid != pg_backend_pid()
  AND query NOT LIKE '%%pg_stat_activity%%'
ORDER BY %s DESC NULLS LAST
LIMIT 500
`, runningQueriesSelectClause(cols), sortCol.sqlExpr)
}

func scanRunningQueriesRows(rows *sql.Rows, cols []runningQueriesColumn) ([][]any, error) {
	var result [][]any

	for rows.Next() {
		values := make([]any, len(cols))
		valuePtrs := make([]any, len(cols))

		for i := range values {
			valuePtrs[i] = &values[i]
		}

		if err := rows.Scan(valuePtrs...); err != nil {
			return nil, fmt.Errorf("scanning row: %w", err)
		}

		row := make([]any, len(cols))
		for i, col := range cols {
			row[i] = formatRunningQueriesValue(values[i], col)
		}
		result = append(result, row)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating rows: %w", err)
	}

	return result, nil
}

func formatRunningQueriesValue(v any, col runningQueriesColumn) any {
	if v == nil {
		return nil
	}

	switch col.Type {
	case funcapi.FieldTypeString:
		s := fmt.Sprintf("%v", v)
		// Truncate long strings (like query text)
		if col.Name == "query" && len(s) > maxQueryTextLength {
			s = strmutil.TruncateText(s, maxQueryTextLength)
		}
		return s
	case funcapi.FieldTypeInteger:
		switch val := v.(type) {
		case int64:
			return val
		case int32:
			return int64(val)
		case int:
			return int64(val)
		default:
			return v
		}
	case funcapi.FieldTypeDuration:
		switch val := v.(type) {
		case float64:
			return val
		case int64:
			return float64(val)
		default:
			return v
		}
	case funcapi.FieldTypeTimestamp:
		// The datetime transform renders epoch milliseconds.
		if t, ok := v.(time.Time); ok {
			return t.UnixMilli()
		}
		return v
	default:
		return v
	}
}
