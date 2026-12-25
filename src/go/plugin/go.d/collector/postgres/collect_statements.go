// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlquery"
)

// SQLSTATEs that mean pg_stat_statements is missing, not preloaded or not readable: the source is detected again
// instead of retried.
const (
	sqlStateUndefinedTable         = "42P01"
	sqlStateUndefinedColumn        = "42703"
	sqlStateUndefinedFunction      = "42883"
	sqlStateUndefinedObject        = "42704" // its settings, when the library is not preloaded
	sqlStateInvalidSchemaName      = "3F000"
	sqlStateInsufficientPrivilege  = "42501"
	sqlStateObjectNotInPrereqState = "55000"
)

func statementSourceGone(err error) bool {
	if errors.Is(err, sql.ErrNoRows) {
		return true // extension was dropped
	}
	if _, ok := errors.AsType[untrustedStatementSource](err); ok {
		return true
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return false
	}
	switch pgErr.Code {
	case sqlStateUndefinedTable, sqlStateUndefinedColumn, sqlStateUndefinedFunction, sqlStateUndefinedObject,
		sqlStateInvalidSchemaName, sqlStateInsufficientPrivilege, sqlStateObjectNotInPrereqState:
		return true
	}
	return false
}

// statementSourceColumns select a statementSourceID from the extension e and its schema n.
const statementSourceColumns = `n.nspname,
       ` + pgfunc.UntrustedOwnerSQL + ` AS untrusted_owner,
       e.extversion,
       pg_catalog.current_setting('server_version_num')::integer AS server_version,
       pg_catalog.to_char(pg_catalog.pg_postmaster_start_time() AT TIME ZONE 'UTC',
                          'YYYY-MM-DD"T"HH24:MI:SS.US"Z"') AS started`

// queryStatementExtension finds the extension when the monitoring role may execute its function: revoking EXECUTE
// turns query statistics off.
//
// Any user who may create objects in the extension's schema can take the name of a view that the installed version
// does not have, and PostgreSQL runs the functions of a view with the rights of the user who reads it. So has_info
// requires that the extension owns the view.
//
// A grant on the two columns the collector reads is enough. They are looked up in pg_attribute, because
// has_column_privilege fails for the name of a column that another user's view does not have.
func queryStatementExtension() string {
	return `
SELECT coalesce(pg_catalog.current_setting('pg_stat_statements.max', true), '') AS max,
       pg_catalog.current_setting('block_size') AS block_size,
       EXISTS (
         SELECT 1
         FROM pg_catalog.pg_class c
                  JOIN pg_catalog.pg_depend d ON d.objid OPERATOR(pg_catalog.=) c.oid
         WHERE c.relnamespace OPERATOR(pg_catalog.=) n.oid
           AND c.relname OPERATOR(pg_catalog.=) 'pg_stat_statements_info'
           AND d.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
           AND d.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_extension'::pg_catalog.regclass
           AND d.refobjid OPERATOR(pg_catalog.=) e.oid
           AND d.deptype OPERATOR(pg_catalog.=) 'e'
           AND (
             SELECT pg_catalog.count(*)
             FROM pg_catalog.pg_attribute a
             WHERE a.attrelid OPERATOR(pg_catalog.=) c.oid
               AND a.attname OPERATOR(pg_catalog.=) ANY (ARRAY['dealloc', 'stats_reset']::pg_catalog.name[])
               AND pg_catalog.has_column_privilege(c.oid, a.attnum, 'SELECT')
           ) OPERATOR(pg_catalog.=) 2
       ) AS has_info,
       ` + statementSourceColumns + `
FROM pg_catalog.pg_extension e
         JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) e.extnamespace
         JOIN pg_catalog.pg_proc p ON p.pronamespace OPERATOR(pg_catalog.=) n.oid
    AND p.proname OPERATOR(pg_catalog.=) 'pg_stat_statements' AND p.pronargs OPERATOR(pg_catalog.=) 1
WHERE e.extname OPERATOR(pg_catalog.=) 'pg_stat_statements'
  AND pg_catalog.has_function_privilege(p.oid, 'EXECUTE');
`
}

// statementSourceID identifies the capabilities used to interpret a snapshot, and the schema of the extension: after
// ALTER EXTENSION ... SET SCHEMA the old names are free for other users' objects.
type statementSourceID struct {
	schema         string
	untrustedOwner string // see pgfunc.UntrustedOwnerSQL; empty in every source that is read
	version        string // installed SQL extension version
	serverVersion  int    // PostgreSQL server_version_num
	started        string // UTC postmaster start with microsecond precision, independent of session formatting
}

// untrustedStatementSource is the error of an extension with a pgfunc.UntrustedOwnerSQL finding, which it holds.
type untrustedStatementSource string

func (owner untrustedStatementSource) Error() string {
	return pgfunc.UntrustedOwnerReason("pg_stat_statements", string(owner))
}

// statementSource is the installed pg_stat_statements: where it lives and which columns its version has.
type statementSource struct {
	statementSourceID
	function   string // schema-qualified pg_stat_statements function, quoted
	info       string // schema-qualified pg_stat_statements_info view (1.9+), quoted; empty without a readable one
	execTime   string // total_exec_time (1.8+) or total_time
	planning   bool   // plans and total_plan_time (1.8+)
	toplevel   bool   // 1.9+
	statsSince bool   // 1.11+
	max        int64  // pg_stat_statements.max
	blockSize  int64
}

// From PostgreSQL 14 the backend keeps separate top-level and nested entries even when the
// installed SQL definition predates the toplevel column and hides part of their identity.
func (s *statementSource) entriesOnly() bool {
	return s.serverVersion >= pgVersion14 && !s.toplevel
}

// detectStatementSource returns nil when pg_stat_statements is not installed in the DSN database, its library is
// not preloaded (the setting exists only then) or the monitoring role may not execute it.
func (c *Collector) detectStatementSource() (*statementSource, error) {
	var maxEntries, blockSize string
	var hasInfo bool
	var id statementSourceID
	err := c.queryRow(queryStatementExtension(),
		&maxEntries, &blockSize, &hasInfo, &id.schema, &id.untrustedOwner, &id.version, &id.serverVersion, &id.started)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if maxEntries == "" {
		return nil, nil
	}
	if id.untrustedOwner != "" {
		return nil, untrustedStatementSource(id.untrustedOwner)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()
	cols, err := sqlquery.FetchTableColumns(ctx, c.db, id.schema, "pg_stat_statements", sqlquery.PlaceholderDollar, nil)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, nil
	}

	src := &statementSource{
		statementSourceID: id,
		function:          pgx.Identifier{id.schema, "pg_stat_statements"}.Sanitize(),
		execTime:          "total_time",
		planning:          cols["plans"] && cols["total_plan_time"],
		toplevel:          cols["toplevel"],
		statsSince:        cols["stats_since"],
		max:               parseInt(maxEntries),
		blockSize:         parseInt(blockSize),
	}
	if cols["total_exec_time"] {
		src.execTime = "total_exec_time"
	}
	if hasInfo {
		src.info = pgx.Identifier{id.schema, "pg_stat_statements_info"}.Sanitize()
	}
	for _, col := range []string{"userid", "dbid", "queryid", "calls", "rows", src.execTime,
		"shared_blks_hit", "shared_blks_read", "temp_blks_read", "temp_blks_written"} {
		if !cols[col] {
			return nil, fmt.Errorf("pg_stat_statements has no column '%s'", col)
		}
	}
	return src, nil
}

// statementFacts are read with every snapshot, so reloads, restarts and grants are seen at the next read.
type statementFacts struct {
	statementSourceID
	roleOID       int64
	track         string
	trackPlanning bool
	now           float64 // the snapshot's server time, Unix seconds
	readAllStats  bool
	dealloc       sql.NullInt64   // pg_stat_statements_info.dealloc (1.9+)
	deallocReset  sql.NullFloat64 // pg_stat_statements_info.stats_reset, Unix seconds
}

func (f statementFacts) sameVisibility(other statementFacts) bool {
	return f.readAllStats == other.readAllStats && f.roleOID == other.roleOID
}

// Counters and reset metadata live in PostgreSQL shared memory. A SQL transaction alone cannot freeze both.
func (f statementFacts) sameScan(other statementFacts) bool {
	return f.statementSourceID == other.statementSourceID && f.deallocReset == other.deallocReset &&
		f.sameVisibility(other) && f.track == other.track && f.trackPlanning == other.trackPlanning
}

// queryStatementFacts reads what decides how the next snapshot is interpreted. pg_has_role covers superusers.
func queryStatementFacts(src *statementSource) string {
	// Older backends check membership, including NOINHERIT memberships. PostgreSQL 15+ checks inherited privileges.
	readAllStats := "MEMBER"
	if src.serverVersion >= pgVersion15 {
		readAllStats = "USAGE"
	}
	return `
SELECT pg_catalog.current_setting('pg_stat_statements.track') AS track,
       coalesce(pg_catalog.current_setting('pg_stat_statements.track_planning', true), 'off') AS track_planning,
       extract(epoch from pg_catalog.now())::double precision AS now,
       pg_catalog.pg_has_role('pg_read_all_stats', '` + readAllStats + `') AS read_all_stats,
       r.oid::bigint AS role_oid,
       ` + statementSourceColumns + `
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) e.extnamespace
JOIN pg_catalog.pg_roles r ON r.rolname OPERATOR(pg_catalog.=) current_user
WHERE e.extname OPERATOR(pg_catalog.=) 'pg_stat_statements';
`
}

func queryStatementEvictions(src *statementSource) string {
	return `
SELECT dealloc, extract(epoch from stats_reset)::double precision AS dealloc_reset
FROM ` + src.info + `;
`
}

// readStatementFacts reads the info view only when the facts show that src still describes the extension. The view is
// not part of the facts query, because PostgreSQL can already run its functions while it plans a query.
func (c *Collector) readStatementFacts(src *statementSource) (statementFacts, error) {
	var f statementFacts
	var trackPlanning string
	err := c.queryRow(queryStatementFacts(src),
		&f.track, &trackPlanning, &f.now, &f.readAllStats, &f.roleOID,
		&f.schema, &f.untrustedOwner, &f.version, &f.serverVersion, &f.started)
	if err != nil {
		return f, err
	}
	f.trackPlanning = trackPlanning == "on"
	if src.info == "" || f.statementSourceID != src.statementSourceID {
		return f, nil
	}
	err = c.queryRow(queryStatementEvictions(src), &f.dealloc, &f.deallocReset)
	return f, err
}

// queryStatements selects one fixed column list for every version; columns a version lacks are constants.
// showtext := false: the text is not needed and costs a read of the query-text file.
func queryStatements(src *statementSource) string {
	toplevel, plans, planTime, since := "true", "0::bigint", "0::float8", "0::float8"
	if src.toplevel {
		toplevel = "toplevel"
	}
	if src.planning {
		plans, planTime = "plans", "total_plan_time"
	}
	if src.statsSince {
		since = "extract(epoch from stats_since)::float8"
	}
	return `
SELECT userid::int8,
       dbid::int8,
       queryid,
       ` + toplevel + ` AS toplevel,
       calls,
       ` + src.execTime + ` AS exec_time,
       ` + plans + ` AS plans,
       ` + planTime + ` AS plan_time,
       rows,
       shared_blks_hit,
       shared_blks_read,
       temp_blks_read,
       temp_blks_written,
       ` + since + ` AS since
FROM ` + src.function + `(false);
`
}

// readStatementEntries counts all visible entries and records identifiable top-level counters when supported.
func (c *Collector) readStatementEntries(src *statementSource, facts statementFacts, dst map[statementKey]statementCounters) (int64, error) {
	if src.entriesOnly() {
		var count int64
		err := c.queryRow("SELECT count(*) FROM "+src.function+"(false);", &count)
		return count, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout.Duration())
	defer cancel()

	rows, err := c.db.QueryContext(ctx, queryStatements(src))
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()

	var (
		userid, dbid int64
		queryid      sql.NullInt64
		toplevel     bool
		v            statementCounters
		entries      int64
	)
	dest := []any{&userid, &dbid, &queryid, &toplevel, &v.calls, &v.execTime, &v.plans, &v.planTime, &v.rows,
		&v.sharedHit, &v.sharedRead, &v.tempRead, &v.tempWritten, &v.since}
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return 0, err
		}
		entries++
		// The function masks only other roles' query IDs. Check the visibility of the rows themselves in
		// case a grant and a revoke both fall between the surrounding facts queries.
		if userid != facts.roleOID && queryid.Valid != facts.readAllStats {
			return 0, errStatementSnapshotChanged
		}
		// Without pg_read_all_stats, other roles' entries have no queryid and cannot be told apart.
		if !queryid.Valid || !toplevel {
			continue
		}
		dst[statementKey{userid: uint32(userid), dbid: uint32(dbid), queryid: queryid.Int64}] = v
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return entries, nil
}

// queryOwnStatements selects the top-level entries of Netdata's own statements: their recorded text starts with the
// marker. Reading texts loads the query-text file, so this runs only when the statements are ranked.
func queryOwnStatements(src *statementSource) string {
	toplevel := ""
	if src.toplevel {
		toplevel = "toplevel AND "
	}
	return `
SELECT userid::int8, dbid::int8, queryid
FROM ` + src.function + `(true)
WHERE ` + toplevel + pgfunc.OwnStatementSQL("query") + `;
`
}

// readOwnStatements returns the top-level entries of Netdata's own statements.
func (c *Collector) readOwnStatements(src *statementSource) (map[statementKey]bool, error) {
	own := make(map[statementKey]bool)
	var key statementKey
	err := c.queryRows(queryOwnStatements(src), func(column, value string, end bool) {
		switch column {
		case "userid":
			key.userid = uint32(parseInt(value))
		case "dbid":
			key.dbid = uint32(parseInt(value))
		case "queryid":
			key.queryid = parseInt(value)
		}
		if end {
			own[key] = true
		}
	})
	if err != nil {
		return nil, err
	}
	return own, nil
}

// queryStatementNames resolves the given database and role OIDs; both lists are sorted and non-empty.
func queryStatementNames(dbids, userids []uint32) string {
	return `
SELECT 'database' AS kind, oid::int8, datname::text AS name FROM pg_database WHERE oid IN (` + joinOIDs(dbids) + `)
UNION ALL
SELECT 'user' AS kind, oid::int8, rolname::text AS name FROM pg_roles WHERE oid IN (` + joinOIDs(userids) + `);
`
}

func joinOIDs(oids []uint32) string {
	parts := make([]string, len(oids))
	for i, oid := range oids {
		parts[i] = strconv.FormatUint(uint64(oid), 10)
	}
	return strings.Join(parts, ",")
}

// resolveStatementNames returns database and role names by OID; an OID without a row is absent. On error both maps
// are nil.
func (c *Collector) resolveStatementNames(keys []statementKey) (dbs, users map[uint32]string, err error) {
	var dbids, userids []uint32
	for _, k := range keys {
		dbids, userids = append(dbids, k.dbid), append(userids, k.userid)
	}
	slices.Sort(dbids)
	slices.Sort(userids)
	dbids, userids = slices.Compact(dbids), slices.Compact(userids)

	dbs, users = make(map[uint32]string), make(map[uint32]string)
	var kind, name string
	var oid uint32
	err = c.queryRows(queryStatementNames(dbids, userids), func(column, value string, end bool) {
		switch column {
		case "kind":
			kind = value
		case "oid":
			oid = uint32(parseInt(value))
		case "name":
			name = value
		}
		if end {
			if kind == "database" {
				dbs[oid] = name
			} else {
				users[oid] = name
			}
		}
	})
	if err != nil {
		return nil, nil, err
	}
	return dbs, users, nil
}
