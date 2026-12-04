// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// Reasons a listed statement is not explained, besides those of checkStatement. They are shown to the operator.
const (
	reasonHiddenText    = "the monitoring user cannot see its text (grant it pg_read_all_stats)"
	reasonTruncated     = "pg_stat_monitor shortened its text (pg_stat_monitor.pgsm_query_max_len)"
	reasonSQLASCII      = "SQL_ASCII has no declared character encoding for the statement"
	reasonNoDatabase    = "its database no longer exists"
	reasonRolePrivilege = "its role cannot assume the monitoring role, so planning it could run its code with more privileges"
	reasonPlanAllRole   = "plan_all_statements needs a non-superuser monitoring role without server-file access; see the setup documentation"
)

// insufficientPrivilegeText is what the statistics views show instead of another role's statement text.
const insufficientPrivilegeText = "<insufficient privilege>"

// planStatement is a statement of the statistics view that a plan request can name.
type planStatement struct {
	id          string // the top-queries Row ID
	text        string
	database    string           // "" when the database was dropped
	startupName string           // opaque database name used by StartupMessage and pgpass
	databaseOID uint32           // OID of the joined database, zero when unavailable
	user        string           // "" when the role was dropped
	roleOID     uint32           // effective role recorded by the provider, zero when unavailable
	sourceBytes int64            // length of the full text in the provider's encoding
	previewOnly bool             // the selector has only a prefix and must fetch the selected row again
	rolePreview planRoleDecision // the listing server's estimate for the selector
	check       statementCheck
	reason      string // text, database or provenance refusal, independent of the role preview
}

// statementSource reads the verified view using the transaction that holds its lock.
type statementSource struct {
	tx         *sql.Tx
	src        statsViewIdentity
	statements string // grouped source rows used by both ranking and ID lookup
	// maxTextLen is pg_stat_monitor's text limit in bytes, 0 for pg_stat_statements, which keeps the whole text.
	maxTextLen int
	version    int
	planAll    bool
}

// statementColumns are the top-queries columns a plan request reads, in scan order.
var statementColumns = []string{"rowId", "query", "database", "user", "totalTime"}

// statementSource detects the statistics view, its columns and, for pg_stat_monitor, its text limit.
func (f *funcQueryPlan) statementSource(
	ctx context.Context,
	tx *sql.Tx,
	timeout functionTimeout,
	version int,
) (*statementSource, *funcapi.FunctionResponse) {
	locked, resp := lockStatsView(ctx, tx, timeout)
	if resp != nil {
		return nil, resp
	}
	view, err := statsViewColumns(ctx, tx, locked.viewOID)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "reading statistics view columns")
	}
	src := locked.queryStatsSource
	available, err := availableTopQueriesColumns(src, view)
	if err != nil {
		return nil, funcapi.UnavailableResponse(err.Error())
	}
	cols := make([]pgColumn, 0, len(statementColumns)+4)
	for _, name := range statementColumns {
		for _, col := range available {
			if col.Name == name {
				cols = append(cols, col)
			}
		}
	}
	if len(cols) != len(statementColumns) {
		return nil, funcapi.InternalErrorResponse("%s lacks the columns a plan request reads", src.name)
	}

	// Target verification uses private catalog identities independently of the public Top Queries row ID.
	cols = append(cols,
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "roleOID"}, agg: aggKey, src: "userid"},
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "databaseOID"}, agg: aggCatalog, expr: "d.oid"},
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "startupName"}, agg: aggCatalog, expr: databaseStartupBytesSQL},
	)
	source := &statementSource{
		tx:      tx,
		src:     locked,
		version: version,
		planAll: f.router.cfg.Functions.QueryPlan.PlanAllStatements,
	}
	// pg_stat_monitor returns the recorded bytes in the listing database without transcoding them.
	unsupportedEncoding := "d.encoding = pg_catalog.pg_char_to_encoding('SQL_ASCII')"
	var where string
	if src.name == queryStatsSourcePgStatMonitor {
		if !view["dbid"] || !view["queryid"] || !view["cmd_type"] {
			return nil, funcapi.UnavailableResponse("Query Plan requires dbid, queryid and cmd_type in the pg_stat_monitor view")
		}
		// Diagnostic rows can contain the outer session's SQL. Exclude them before choosing a group's text.
		where = "WHERE s.cmd_type OPERATOR(pg_catalog.<>) 0"
		limit, err := pgsmTextLimit(ctx, tx)
		if err != nil {
			return nil, timeout.queryError(ctx, err, "failed to read pg_stat_monitor.pgsm_query_max_len")
		}
		source.maxTextLen = limit
		unsupportedEncoding = "d.encoding <> pg_catalog.pg_char_to_encoding(pg_catalog.current_setting('server_encoding'))"
	}
	cols = append(cols, pgColumn{
		ColumnMeta: funcapi.ColumnMeta{Name: "unsupportedEncoding"},
		agg:        aggCatalog,
		expr:       "CASE WHEN " + unsupportedEncoding + " THEN pg_catalog.pg_encoding_to_char(d.encoding) END",
	})
	source.statements = statementsSQL(src, view, cols, where)
	return source, nil
}

// pgsmTextLimit returns pg_stat_monitor's statement text limit in bytes. pg_settings keeps the number of bytes, where
// current_setting() would answer with a unit, such as "1kB".
func pgsmTextLimit(ctx context.Context, db Queryer) (int, error) {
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

// top returns the statements with the largest total execution time.
func (s *statementSource) top(ctx context.Context, limit int) ([]planStatement, error) {
	return s.query(ctx, rankStatementsSQL(s.statements, "totalTime", limit), true)
}

// byIDs returns the current full rows from the same verified source as the ranking.
func (s *statementSource) byIDs(ctx context.Context, ids []string) (map[string]planStatement, error) {
	inner := `SELECT * FROM (` + s.statements + `) s WHERE s."rowId" = ANY($3::pg_catalog.text[])`
	rows, err := s.query(ctx, inner, false, ids)
	if err != nil {
		return nil, err
	}
	found := make(map[string]planStatement, len(rows))
	for _, row := range rows {
		found[row.id] = row
	}
	return found, nil
}

var errStatsViewChanged = errors.New("statistics view membership or access changed")

func (s *statementSource) readError(ctx context.Context, timeout functionTimeout, err error, operation string) *funcapi.FunctionResponse {
	if ctx.Err() == nil {
		qualified := pgx.Identifier{s.src.schema, string(s.src.name)}.Sanitize()
		if errors.Is(err, errStatsViewChanged) {
			return funcapi.ErrorResponse(503, "The statistics view changed during the request. Check extension membership and view-level SELECT on %s, then retry", qualified)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case "22021", "22P05":
				return funcapi.ErrorResponse(503, "PostgreSQL could not return data from %s because of a character encoding error (SQLSTATE %s). %s",
					qualified, pgErr.Code, pgErr.Message)
			case "42501":
				return funcapi.ErrorResponse(503, "Cannot read %s. Check schema USAGE and view-level SELECT. PostgreSQL reported: %s", qualified, pgErr.Message)
			case "55000":
				return funcapi.ErrorResponse(503, "The statistics view %s is unavailable. %s", qualified, pgErr.Message)
			}
		}
	}
	return timeout.queryError(ctx, err, "%s", operation)
}

// query returns bounded previews for the ranking, or complete text for the requested Row IDs.
// Compare lengths on the server, before client encoding conversion. The full byte length also checks the provider's capture limit.
func (s *statementSource) query(ctx context.Context, inner string, listing bool, lookupArgs ...any) ([]planStatement, error) {
	textExpr := `s."query"`
	previewOnly := "false"
	orderBy := ""
	if listing {
		textExpr = fmt.Sprintf(`pg_catalog.left(s."query", %d)`, maxQueryTextLength)
		previewOnly = `pg_catalog.octet_length(p.text) < pg_catalog.octet_length(s."query")`
		orderBy = ` ORDER BY s."totalTime" DESC NULLS LAST`
	}
	query := verifiedStatsReadSQL + ", " + monitorRolesCTE + ` SELECT s."rowId", p.text, s."database", s."user", pg_catalog.octet_length(s."query"),
		` + planRoleDecisionSQL(s.version, s.planAll) + `,
		s."roleOID", s."databaseOID", s."startupName", verified.ok, s."unsupportedEncoding", ` + previewOnly + `
		FROM verified LEFT JOIN (` + inner + `) s ON verified.ok LEFT JOIN monitor m ON true
		CROSS JOIN LATERAL (SELECT CASE WHEN s."databaseOID" IS NOT NULL AND s."unsupportedEncoding" IS NULL THEN ` + textExpr + ` END AS text) p` + orderBy
	args := append([]any{s.src.extensionOID, s.src.viewOID}, lookupArgs...)
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var found []planStatement
	for rows.Next() {
		var id, text, database, startupName, user, unsupportedEncoding sql.NullString
		var partial sql.NullBool
		var verified bool
		var sourceBytes sql.NullInt64
		var decision planRoleDecision
		var roleOID, databaseOID sql.Null[uint32]
		if err := rows.Scan(&id, &text, &database, &user, &sourceBytes, &decision, &roleOID, &databaseOID, &startupName, &verified, &unsupportedEncoding, &partial); err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !id.Valid { // The verified view has no matching statement.
			continue
		}
		stmt := planStatement{
			id: id.String, text: text.String, database: database.String,
			databaseOID: databaseOID.V, startupName: startupName.String,
			user: user.String, roleOID: roleOID.V,
			rolePreview: decision,
			previewOnly: partial.Bool, sourceBytes: sourceBytes.Int64,
		}
		switch {
		case stmt.databaseOID == 0:
			stmt.reason = reasonNoDatabase
		case unsupportedEncoding.String == "SQL_ASCII":
			stmt.reason = reasonSQLASCII
		case unsupportedEncoding.Valid:
			stmt.reason = fmt.Sprintf("pg_stat_monitor recorded its text in %s, which differs from the listing database encoding", unsupportedEncoding.String)
		default:
			if err := s.check(ctx, &stmt); err != nil {
				return nil, err
			}
		}
		found = append(found, stmt)
	}
	return found, rows.Err()
}

func (s *statementSource) check(ctx context.Context, stmt *planStatement) error {
	var err error
	switch {
	case stmt.text == insufficientPrivilegeText:
		stmt.reason = reasonHiddenText
		return nil
	case s.maxTextLen > 0 && stmt.sourceBytes > int64(s.maxTextLen-utf8.UTFMax):
		// pg_stat_monitor cuts text on a character boundary.
		stmt.reason = reasonTruncated
		return nil
	case stmt.previewOnly:
		stmt.check.command, stmt.check.reason, err = checkStatementPrefix(ctx, stmt.text)
	default:
		stmt.check, err = checkStatementContext(ctx, stmt.text)
	}
	switch {
	case err != nil:
		return err
	case !stmt.check.explainable():
		stmt.reason = stmt.check.reason
	case stmt.roleOID == 0:
		stmt.reason = reasonMissingPlanRole
	}
	return nil
}
