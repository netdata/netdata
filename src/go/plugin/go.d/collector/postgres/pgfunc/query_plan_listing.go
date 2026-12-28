// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/blang/semver/v4"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// CatalogSearchPath makes unqualified names mean PostgreSQL's own objects. PostgreSQL searches pg_temp first unless the
// path names it.
const CatalogSearchPath = "pg_catalog, pg_temp"

// CatalogSearchPathSQL sets CatalogSearchPath until the transaction ends.
const CatalogSearchPathSQL = "SET LOCAL search_path TO " + CatalogSearchPath

const utf8ClientEncodingSQL = "SET LOCAL client_encoding TO UTF8"

type statsViewIdentity struct {
	statsView
	extensionOID uint32
	viewOID      uint32
	canSelect    bool
	extVersion   string
}

const statsViewIdentitySQL = `
SELECT p.oid, p.extname, p.nspname, COALESCE(c.oid, 0::oid) AS view_oid,
       COALESCE(has_table_privilege(c.oid, 'SELECT'), false) AS can_select, p.extversion, p.untrusted_owner
FROM (` + preferredStatsProviderSQL + `) p
LEFT JOIN pg_catalog.pg_class c ON c.relnamespace = p.extnamespace AND c.relname = p.extname AND c.relkind = 'v'
 AND EXISTS (
   SELECT 1 FROM pg_catalog.pg_depend d
   WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.objsubid = 0
     AND d.refclassid = 'pg_catalog.pg_extension'::regclass AND d.refobjid = p.oid AND d.refobjsubid = 0
     AND d.deptype = 'e'
 )`

// ACCESS SHARE keeps the view definition stable. Membership, owner and ACL changes are compatible with
// that lock, so each statement that returns provider rows also checks them in its own snapshot.
const verifiedStatsReadSQL = `WITH verified AS MATERIALIZED (
  SELECT EXISTS (
    SELECT 1 FROM (` + statsViewIdentitySQL + `) p
    WHERE p.oid = $1 AND p.view_oid = $2 AND p.can_select AND p.untrusted_owner = ''
  ) AS ok
)
`

func readStatsViewIdentity(ctx context.Context, tx *sql.Tx) (statsViewIdentity, error) {
	var v statsViewIdentity
	err := tx.QueryRowContext(ctx, statsViewIdentitySQL).Scan(&v.extensionOID, &v.name, &v.schema, &v.viewOID, &v.canSelect, &v.extVersion, &v.untrustedOwner)
	return v, err
}

// lockStatsView verifies the preferred extension's member view before and after locking its qualified name.
func lockStatsView(ctx context.Context, tx *sql.Tx, timeout functionTimeout) (statsViewIdentity, *funcapi.FunctionResponse) {
	view, err := readStatsViewIdentity(ctx, tx)
	if errors.Is(err, sql.ErrNoRows) {
		return statsViewIdentity{}, noQueryStatsResponse()
	}
	if err != nil {
		return statsViewIdentity{}, timeout.queryError(ctx, err, "verifying the query statistics extension")
	}
	if resp := view.refusal(); resp != nil {
		return statsViewIdentity{}, resp
	}
	qualified := view.qualifiedView()
	if view.viewOID == 0 {
		return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan requires %s to be a member view of the %s extension", qualified, view.name)
	}
	if !view.canSelect {
		return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan requires view-level SELECT on %s", qualified)
	}
	if _, err := tx.ExecContext(ctx, "LOCK TABLE "+qualified+" IN ACCESS SHARE MODE"); err != nil {
		var pgErr *pgconn.PgError
		if ctx.Err() == nil && errors.As(err, &pgErr) {
			switch pgErr.Code {
			case sqlStateInsufficientPrivilege:
				return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan cannot lock %s. Check schema USAGE and view-level SELECT", qualified)
			case sqlStateUndefinedTable, sqlStateInvalidSchemaName, sqlStateWrongObjectType, sqlStateLockNotAvailable:
				return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan could not lock the statistics view %s. Retry after extension maintenance", qualified)
			}
		}
		return statsViewIdentity{}, timeout.queryError(ctx, err, "locking statistics view %s", qualified)
	}
	locked, err := readStatsViewIdentity(ctx, tx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return statsViewIdentity{}, timeout.queryError(ctx, err, "rechecking statistics view %s", qualified)
	}
	if resp := locked.refusal(); resp != nil {
		return statsViewIdentity{}, resp
	}
	if locked.viewOID == view.viewOID && !locked.canSelect {
		return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan requires view-level SELECT on %s", qualified)
	}
	if locked != view {
		return statsViewIdentity{}, funcapi.ErrorResponse(503, "The statistics view %s changed during discovery. Retry after extension maintenance", qualified)
	}
	if locked.name == extPgStatMonitor {
		// Earlier SQL interfaces can associate representative text with a different role.
		version, err := semver.ParseTolerant(locked.extVersion)
		if err != nil || version.LT(semver.Version{Major: 2, Minor: 4}) {
			return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan requires pg_stat_monitor 2.4 or later to identify the statement's recorded role. The installed extension version in this database is %q", locked.extVersion)
		}
	}
	return locked, nil
}

func viewAttributeNames(ctx context.Context, tx *sql.Tx, viewOID uint32) (map[string]bool, error) {
	const columnsSQL = `SELECT attname FROM pg_catalog.pg_attribute
WHERE attrelid = $1 AND attnum > 0 AND NOT attisdropped`
	return readColumnNames(ctx, tx, columnsSQL, viewOID)
}

// statsViewReader reads the verified statistics view. It owns the listing connection and the read-only transaction
// that holds the view's lock until close.
type statsViewReader struct {
	conn              *sql.Conn
	tx                *sql.Tx
	sharedMetricsConn bool
	timeout           functionTimeout

	view            statsViewIdentity
	statementsQuery string // provider rows grouped by the requested statement grouping
	// maxTextLen is pg_stat_monitor's text limit in bytes, 0 for pg_stat_statements, which keeps the whole text.
	maxTextLen int
	version    int
	planAll    bool
	recorded   planRecorder
}

// openStatsViewReader starts a statistics read on conn, checks the listing server, and locks and reads its statistics
// view. When the reader cannot open, it closes conn and returns the response that reports why.
func (r *Router) openStatsViewReader(
	ctx context.Context,
	conn *sql.Conn,
	sharedMetricsConn bool,
	timeout functionTimeout,
	grouping statementGrouping,
) (*statsViewReader, *funcapi.FunctionResponse) {
	// The catalog check after LOCK must see commits that occurred while waiting for the lock.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		_ = conn.Close()
		return nil, timeout.queryError(ctx, err, "starting the query statistics transaction")
	}
	reader := &statsViewReader{
		conn:              conn,
		tx:                tx,
		sharedMetricsConn: sharedMetricsConn,
		timeout:           timeout,
		planAll:           r.cfg.Functions.QueryPlan.PlanAllStatements,
	}
	if resp := reader.open(ctx, grouping); resp != nil {
		reader.close()
		return nil, resp
	}
	return reader, nil
}

// close ends the statistics read and releases the listing connection.
func (s *statsViewReader) close() {
	_ = s.tx.Rollback()
	_ = s.conn.Close()
}

// open prepares the transaction and checks the listing server before it detects the statistics view.
func (s *statsViewReader) open(ctx context.Context, grouping statementGrouping) *funcapi.FunctionResponse {
	if _, err := s.tx.ExecContext(ctx, CatalogSearchPathSQL); err != nil {
		return s.timeout.queryError(ctx, err, "setting the query statistics search path")
	}
	if _, err := s.tx.ExecContext(ctx, utf8ClientEncodingSQL); err != nil {
		return s.timeout.queryError(ctx, err, "setting the listing connection's client encoding")
	}
	var encoding string
	err := s.tx.QueryRowContext(ctx, `SELECT current_setting('server_version_num'), current_setting('server_encoding')`).Scan(&s.version, &encoding)
	if err != nil {
		return s.timeout.queryError(ctx, err, "failed to read the listing server version and encoding")
	}
	if resp := unsupportedPlanVersion(s.version); resp != nil {
		return resp
	}
	if encoding == "SQL_ASCII" {
		return funcapi.UnavailableResponse("Query Plan requires a listing database with a declared character encoding. The listing database uses SQL_ASCII.")
	}
	return s.detectView(ctx, grouping)
}

// detectView locks the statistics view and builds the statement query and the plan recorder for the grouping.
func (s *statsViewReader) detectView(ctx context.Context, grouping statementGrouping) *funcapi.FunctionResponse {
	locked, resp := lockStatsView(ctx, s.tx, s.timeout)
	if resp != nil {
		return resp
	}
	s.view = locked
	viewCols, err := viewAttributeNames(ctx, s.tx, locked.viewOID)
	if err != nil {
		return s.timeout.queryError(ctx, err, "reading statistics view columns")
	}
	src := locked.statsView
	cols, resp := planStatementColumns(src, viewCols)
	if resp != nil {
		return resp
	}
	text, resp := s.readTextProvenance(ctx, src, viewCols)
	if resp != nil {
		return resp
	}
	s.maxTextLen = text.maxTextLen
	cols = append(cols, statementColumn{
		ColumnMeta: funcapi.ColumnMeta{Name: "unsupportedEncoding"},
		agg:        aggCatalog,
		expr:       "CASE WHEN " + text.unsupportedEncoding + " THEN pg_catalog.pg_encoding_to_char(d.encoding) END",
	})
	recorded, err := detectRecordedPlans(ctx, s.tx, src, viewCols)
	if err != nil {
		return s.timeout.queryError(ctx, err, "failed to detect recorded plans")
	}
	if col, ok := recorded.planCountColumn(); ok {
		cols = append(cols, col)
	}
	group, resp := groupStatements(grouping, s.version, viewCols)
	if resp != nil {
		return resp
	}
	recorded.keys, recorded.topLevelOnly = group.keys, group.topLevelOnly
	s.recorded = recorded
	cols = append(cols, queryPlanRowIDColumn(group.keys, identityKeys(viewCols), cols))

	var filters []string
	if text.filter != "" {
		filters = append(filters, text.filter)
	}
	if group.topLevelOnly {
		filters = append(filters, "s.toplevel")
	}
	fromSuffix := group.join
	if len(filters) > 0 {
		fromSuffix += " WHERE " + strings.Join(filters, " AND ")
	}
	s.statementsQuery = statementsSQL(src, viewCols, cols, group.keys, fromSuffix)
	return nil
}

// queryPlanRowIDColumn is the private column with the Row ID that Query Plan lists a statement by: its own Row ID when
// the statements group by Row ID. A chart groups the rows of one database, role and query ID, which on PostgreSQL 14
// and later are top-level only; pg_stat_monitor also keeps them apart by application and client, so a chart names
// the Row ID of its application and client with the most time.
func queryPlanRowIDColumn(groupKeys, identity []string, cols []statementColumn) statementColumn {
	col := statementColumn{ColumnMeta: funcapi.ColumnMeta{Name: "queryPlanRowId"}, agg: aggRowID}
	if slices.Equal(groupKeys, identity) {
		return col
	}
	total := cols[slices.IndexFunc(cols, func(c statementColumn) bool { return c.Name == "totalTime" })]
	col.agg, col.keys, col.totalSrc = aggTopRowID, identity, total.src
	return col
}

// planStatementColumns returns the statement columns a plan request reads, followed by the private identities that
// target verification and plan capture use.
func planStatementColumns(src statsView, viewCols map[string]bool) ([]statementColumn, *funcapi.FunctionResponse) {
	available, err := availableColumns(src, viewCols)
	if err != nil {
		return nil, funcapi.UnavailableResponse(err.Error())
	}
	cols := slices.DeleteFunc(available, func(col statementColumn) bool {
		return !slices.Contains(sharedStatementColumns, col.Name)
	})
	if len(cols) != len(sharedStatementColumns) {
		return nil, funcapi.InternalErrorResponse("%s lacks the columns a plan request reads", src.name)
	}

	// Target verification uses private catalog identities independently of the public Top Queries row ID.
	return append(cols,
		statementColumn{ColumnMeta: funcapi.ColumnMeta{Name: "roleOID"}, agg: aggKey, src: "userid"},
		statementColumn{ColumnMeta: funcapi.ColumnMeta{Name: "databaseOID"}, agg: aggCatalog, expr: "d.oid"},
		statementColumn{ColumnMeta: funcapi.ColumnMeta{Name: "datallowconn"}, agg: aggCatalog, expr: "d.datallowconn"},
		statementColumn{
			ColumnMeta: funcapi.ColumnMeta{Name: "startupName"},
			agg:        aggCatalog,
			expr:       databaseStartupBytesSQL,
		},
		// Plan capture looks statements up by the pg_stat_statements identity its charts use.
		statementColumn{ColumnMeta: funcapi.ColumnMeta{Name: "statementDBID"}, agg: aggKey, src: "dbid"},
		statementColumn{ColumnMeta: funcapi.ColumnMeta{Name: "queryID"}, agg: aggKey, src: "queryid"},
	), nil
}

// textProvenance says how the provider's statement text is read: the filter that keeps diagnostic rows out of a
// group's text, the text limit in bytes (0 keeps the whole text), and the condition of a database whose recorded text
// the listing database cannot return.
type textProvenance struct {
	filter              string
	maxTextLen          int
	unsupportedEncoding string
}

func (s *statsViewReader) readTextProvenance(
	ctx context.Context,
	src statsView,
	viewCols map[string]bool,
) (textProvenance, *funcapi.FunctionResponse) {
	if src.name != extPgStatMonitor {
		return textProvenance{unsupportedEncoding: "d.encoding = pg_catalog.pg_char_to_encoding('SQL_ASCII')"}, nil
	}
	if !viewCols["dbid"] || !viewCols["queryid"] || !viewCols["cmd_type"] {
		return textProvenance{}, funcapi.UnavailableResponse("Query Plan requires dbid, queryid and cmd_type in the pg_stat_monitor view")
	}
	limit, err := pgsmTextLimit(ctx, s.tx)
	if err != nil {
		return textProvenance{}, s.timeout.queryError(ctx, err, "failed to read pg_stat_monitor.pgsm_query_max_len")
	}
	return textProvenance{
		// Diagnostic rows can contain the outer session's SQL. Exclude them before choosing a group's text, as
		// pgsmPlanRowFilter does for recorded plans.
		filter:     "s.cmd_type OPERATOR(pg_catalog.<>) 0",
		maxTextLen: limit,
		// pg_stat_monitor returns the recorded bytes in the listing database without transcoding them.
		unsupportedEncoding: "d.encoding <> pg_catalog.pg_char_to_encoding(pg_catalog.current_setting('server_encoding'))",
	}, nil
}

// statementGroups says how provider rows group into statements: the grouping keys, the join that keeps charted
// statements and whether only top-level executions count.
type statementGroups struct {
	keys         []string
	join         string
	topLevelOnly bool
}

func groupStatements(
	grouping statementGrouping,
	version int,
	viewCols map[string]bool,
) (statementGroups, *funcapi.FunctionResponse) {
	if grouping != groupByChartIdentity {
		return statementGroups{keys: identityKeys(viewCols)}, nil
	}
	group := statementGroups{keys: []string{"dbid", "userid", "queryid"}, join: captureIdentityJoin}
	// PG12/13 chart the whole triple. Since PG14 only top-level statements can be ranked.
	if version >= pgVersion14 {
		if !viewCols["toplevel"] {
			return statementGroups{}, funcapi.UnavailableResponse("plan history needs toplevel in the statistics view on PostgreSQL 14 or later")
		}
		group.topLevelOnly = true
	}
	return group, nil
}

// pgsmTextLimit returns pg_stat_monitor's statement text limit in bytes. pg_settings keeps the number of bytes, where
// current_setting() would answer with a unit, such as "1kB".
func pgsmTextLimit(ctx context.Context, db queryer) (int, error) {
	var limit sql.NullString
	query := "SELECT setting FROM pg_catalog.pg_settings WHERE name = 'pg_stat_monitor.pgsm_query_max_len'"
	if err := db.QueryRowContext(ctx, query).Scan(&limit); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	if !limit.Valid {
		// The library is not loaded, so the view holds no statements.
		return 0, nil
	}
	n, err := strconv.Atoi(limit.String)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("unexpected value %q", limit.String)
	}
	return n, nil
}
