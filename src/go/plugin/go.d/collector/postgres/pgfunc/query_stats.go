// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"

	"github.com/blang/semver/v4"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// queryStatsSourceName names a supported query statistics view; each extension names its view after itself.
type queryStatsSourceName string

const (
	queryStatsSourcePgStatMonitor    queryStatsSourceName = "pg_stat_monitor"
	queryStatsSourcePgStatStatements queryStatsSourceName = "pg_stat_statements"
)

// queryStatsSource is an installed query statistics extension and the schema holding its view.
type queryStatsSource struct {
	name   queryStatsSourceName
	schema string
}

func (s queryStatsSource) found() bool { return s.name != "" }

func (s queryStatsSource) qualifiedView() string {
	return pgx.Identifier{s.schema, string(s.name)}.Sanitize()
}

// Choose the installed provider before testing its view. An unusable preferred provider must be reported.
const preferredStatsProviderSQL = `
SELECT e.oid, e.extname, e.extversion, e.extnamespace, n.nspname
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) e.extnamespace
WHERE e.extname OPERATOR(pg_catalog.=) ANY (ARRAY['pg_stat_monitor', 'pg_stat_statements']::pg_catalog.name[])
ORDER BY (e.extname OPERATOR(pg_catalog.=) 'pg_stat_monitor') DESC
LIMIT 1`

const catalogSearchPathSQL = "SET LOCAL search_path TO pg_catalog, pg_temp"

const planClientEncodingSQL = "SET LOCAL client_encoding TO UTF8"

type statsRead struct {
	conn         *sql.Conn
	tx           *sql.Tx
	usingMetrics bool
}

func (r *router) beginStatsRead(ctx context.Context, timeout functionTimeout) (*statsRead, *funcapi.FunctionResponse) {
	conn, usingMetrics, resp := r.conn(ctx, timeout)
	if resp != nil {
		return nil, resp
	}
	return beginStatsReadOn(ctx, conn, usingMetrics, timeout)
}

// beginStatsReadOn starts a statistics read on conn, which it closes when the read cannot start.
func beginStatsReadOn(
	ctx context.Context,
	conn *sql.Conn,
	usingMetrics bool,
	timeout functionTimeout,
) (*statsRead, *funcapi.FunctionResponse) {
	// The catalog check after LOCK must see commits that occurred while waiting for the lock.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: true})
	if err != nil {
		_ = conn.Close()
		return nil, timeout.queryError(ctx, err, "starting the query statistics transaction")
	}
	read := &statsRead{conn: conn, tx: tx, usingMetrics: usingMetrics}
	if _, err := tx.ExecContext(ctx, catalogSearchPathSQL); err != nil {
		read.close()
		return nil, timeout.queryError(ctx, err, "setting the query statistics search path")
	}
	if _, err := tx.ExecContext(ctx, planClientEncodingSQL); err != nil {
		read.close()
		return nil, timeout.queryError(ctx, err, "setting the listing connection's client encoding")
	}
	return read, nil
}

func (r *statsRead) close() {
	_ = r.tx.Rollback()
	_ = r.conn.Close()
}

type statsViewIdentity struct {
	queryStatsSource
	extensionOID uint32
	viewOID      uint32
	canSelect    bool
	extVersion   string
}

const statsViewIdentitySQL = `
SELECT p.oid, p.extname, p.nspname, COALESCE(c.oid, 0::oid) AS view_oid,
       COALESCE(has_table_privilege(c.oid, 'SELECT'), false) AS can_select, p.extversion
FROM (` + preferredStatsProviderSQL + `) p
LEFT JOIN pg_catalog.pg_class c ON c.relnamespace = p.extnamespace AND c.relname = p.extname AND c.relkind = 'v'
 AND EXISTS (
   SELECT 1 FROM pg_catalog.pg_depend d
   WHERE d.classid = 'pg_catalog.pg_class'::regclass AND d.objid = c.oid AND d.objsubid = 0
     AND d.refclassid = 'pg_catalog.pg_extension'::regclass AND d.refobjid = p.oid AND d.refobjsubid = 0
     AND d.deptype = 'e'
 )`

// ACCESS SHARE keeps the view definition stable. Membership and ACL changes are compatible with
// that lock, so each statement that returns provider rows also checks them in its own snapshot.
const verifiedStatsReadSQL = `WITH verified AS MATERIALIZED (
  SELECT EXISTS (
    SELECT 1 FROM (` + statsViewIdentitySQL + `) p
    WHERE p.oid = $1 AND p.view_oid = $2 AND p.can_select
  ) AS ok
)
`

func readStatsViewIdentity(ctx context.Context, tx *sql.Tx) (statsViewIdentity, error) {
	var v statsViewIdentity
	err := tx.QueryRowContext(ctx, statsViewIdentitySQL).Scan(&v.extensionOID, &v.name, &v.schema, &v.viewOID, &v.canSelect, &v.extVersion)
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
			case "42501":
				return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan cannot lock %s. Check schema USAGE and view-level SELECT", qualified)
			case sqlStateUndefinedTable, "3F000", "42809", sqlStateLockNotAvailable:
				return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan could not lock the statistics view %s. Retry after extension maintenance", qualified)
			}
		}
		return statsViewIdentity{}, timeout.queryError(ctx, err, "locking statistics view %s", qualified)
	}
	locked, err := readStatsViewIdentity(ctx, tx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return statsViewIdentity{}, timeout.queryError(ctx, err, "rechecking statistics view %s", qualified)
	}
	if locked.viewOID == view.viewOID && !locked.canSelect {
		return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan requires view-level SELECT on %s", qualified)
	}
	if locked != view {
		return statsViewIdentity{}, funcapi.ErrorResponse(503, "The statistics view %s changed during discovery. Retry after extension maintenance", qualified)
	}
	if locked.name == queryStatsSourcePgStatMonitor {
		// Earlier SQL interfaces can associate representative text with a different role.
		version, err := semver.ParseTolerant(locked.extVersion)
		if err != nil || version.LT(semver.Version{Major: 2, Minor: 4}) {
			return statsViewIdentity{}, funcapi.ErrorResponse(503, "Query Plan requires pg_stat_monitor 2.4 or later to identify the statement's recorded role. The installed extension version in this database is %q", locked.extVersion)
		}
	}
	return locked, nil
}

func statsViewColumns(ctx context.Context, tx *sql.Tx, viewOID uint32) (map[string]bool, error) {
	const columnsSQL = `SELECT attname FROM pg_catalog.pg_attribute
WHERE attrelid = $1 AND attnum > 0 AND NOT attisdropped`
	return readColumnNames(ctx, tx, columnsSQL, viewOID)
}

func readColumnNames(ctx context.Context, db Queryer, query string, args ...any) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
