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
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/sqlcheck"
)

// Provider refusals shown for statements whose complete text cannot be used.
const (
	reasonHiddenText = "the monitoring user cannot see its text (grant it pg_read_all_stats)"
	reasonTruncated  = "pg_stat_monitor shortened its text (pg_stat_monitor.pgsm_query_max_len)"
	reasonSQLASCII   = "SQL_ASCII has no declared character encoding for the statement"
	reasonNoDatabase = "its database no longer exists"
)

// insufficientPrivilegeText is what the statistics views show instead of another role's statement text.
const insufficientPrivilegeText = "<insufficient privilege>"

// planStatement is a statement of the statistics view that a plan request can name.
type planStatement struct {
	rowID        string // the top-queries Row ID
	text         string
	database     string           // "" when the database was dropped
	startupName  string           // opaque database name used by StartupMessage and pgpass
	databaseOID  uint32           // OID of the joined database, zero when unavailable
	roleName     string           // "" when the role was dropped
	roleOID      uint32           // effective role recorded by the provider, zero when unavailable
	sourceBytes  int64            // length of the full text in the provider's encoding
	previewOnly  bool             // the selector has only a prefix and must fetch the selected row again
	rolePreview  planRoleDecision // the listing server's estimate for the selector
	command      string           // safe leading keyword for a selector label
	planSQL      string           // checked complete SQL, with the trailing separator removed
	squashedList bool
	refusal      string // text, database or provenance refusal, independent of the role preview
	// recordedPlans counts the plan IDs the provider recorded for the statement, 0 when its text is unavailable.
	recordedPlans int64
	identity      statementIdentity
}

// statementIdentity is the pg_stat_statements identity of a statement: the database and role OIDs the provider
// recorded, and the query ID. pg_stat_monitor computes the same query ID. Several Row IDs can share one identity.
type statementIdentity struct {
	databaseOID uint32
	roleOID     uint32
	queryID     int64
}

// A provider row is a Top Queries row. A chart combines applications and clients of one statement.
type statementScope int

const (
	providerRows statementScope = iota
	chartedStatements
)

// statementSource reads the verified view using the transaction that holds its lock.
type statementSource struct {
	tx         *sql.Tx
	view       statsViewIdentity
	statements string // provider rows grouped for the requested scope
	// maxTextLen is pg_stat_monitor's text limit in bytes, 0 for pg_stat_statements, which keeps the whole text.
	maxTextLen int
	version    int
	planAll    bool
	recorded   recordedPlanSource
}

// These public columns share their SQL definitions with Top Queries.
var planSourceColumns = []string{"rowId", "query", "database", "user", "totalTime"}

// openStatementSource detects the statistics view, its columns and, for pg_stat_monitor, its text limit.
func (r *Router) openStatementSource(
	ctx context.Context,
	tx *sql.Tx,
	timeout functionTimeout,
	version int,
	scope statementScope,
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
	cols := slices.DeleteFunc(available, func(col pgColumn) bool {
		return !slices.Contains(planSourceColumns, col.Name)
	})
	if len(cols) != len(planSourceColumns) {
		return nil, funcapi.InternalErrorResponse("%s lacks the columns a plan request reads", src.name)
	}

	// Target verification uses private catalog identities independently of the public Top Queries row ID.
	cols = append(cols,
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "roleOID"}, agg: aggKey, src: "userid"},
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "databaseOID"}, agg: aggCatalog, expr: "d.oid"},
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "startupName"}, agg: aggCatalog, expr: databaseStartupBytesSQL},
		// Plan capture looks statements up by the pg_stat_statements identity its charts use.
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "statementDBID"}, agg: aggKey, src: "dbid"},
		pgColumn{ColumnMeta: funcapi.ColumnMeta{Name: "queryID"}, agg: aggKey, src: "queryid"},
	)
	source := &statementSource{
		tx:      tx,
		view:    locked,
		version: version,
		planAll: r.cfg.Functions.QueryPlan.PlanAllStatements,
	}
	// pg_stat_monitor returns the recorded bytes in the listing database without transcoding them.
	unsupportedEncoding := "d.encoding = pg_catalog.pg_char_to_encoding('SQL_ASCII')"
	var filters []string
	if src.name == queryStatsSourcePgStatMonitor {
		if !view["dbid"] || !view["queryid"] || !view["cmd_type"] {
			return nil, funcapi.UnavailableResponse("Query Plan requires dbid, queryid and cmd_type in the pg_stat_monitor view")
		}
		// Diagnostic rows can contain the outer session's SQL. Exclude them before choosing a group's text.
		filters = append(filters, "s.cmd_type OPERATOR(pg_catalog.<>) 0")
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
	if source.recorded, err = detectRecordedPlans(ctx, tx, src, view); err != nil {
		return nil, timeout.queryError(ctx, err, "failed to detect recorded plans")
	}
	if col, ok := source.recorded.countColumn(); ok {
		cols = append(cols, col)
	}
	keys := identityKeys(view)
	var fromSuffix string
	if scope == chartedStatements {
		keys = []string{"dbid", "userid", "queryid"}
		fromSuffix = captureIdentityJoin
		// PG12/13 chart the whole triple. Since PG14 only top-level statements can be ranked.
		if version >= pgVersion14 {
			if !view["toplevel"] {
				return nil, funcapi.UnavailableResponse("plan history needs toplevel in the statistics view on PostgreSQL 14 or later")
			}
			filters = append(filters, "s.toplevel")
			source.recorded.topLevelOnly = true
		}
	}
	source.recorded.keys = keys
	if len(filters) > 0 {
		fromSuffix += " WHERE " + strings.Join(filters, " AND ")
	}
	source.statements = statementsSQL(src, view, cols, keys, fromSuffix)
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

// rankedStatements returns the statements with the largest total execution time.
func (s *statementSource) rankedStatements(ctx context.Context, limit int) ([]planStatement, error) {
	inner := rankStatementsSQL(s.statements, "totalTime", limit)
	preview := fmt.Sprintf(`pg_catalog.left(s."query", %d)`, maxQueryTextLength)
	// Compare lengths on the server, before client encoding conversion.
	query := s.verifiedRowsSQL(inner, preview, `pg_catalog.octet_length(p.text) < pg_catalog.octet_length(s."query")`)
	return s.readStatements(ctx, query+` ORDER BY s."totalTime" DESC NULLS LAST`)
}

// statementsByID returns the current full rows from the same verified source as the ranking.
func (s *statementSource) statementsByID(ctx context.Context, ids []string) (map[string]planStatement, error) {
	inner := `SELECT * FROM (` + s.statements + `) s WHERE s."rowId" = ANY($3::pg_catalog.text[])`
	rows, err := s.readStatements(ctx, s.verifiedRowsSQL(inner, `s."query"`, "false"), ids)
	if err != nil {
		return nil, err
	}
	found := make(map[string]planStatement, len(rows))
	for _, row := range rows {
		found[row.rowID] = row
	}
	return found, nil
}

var errStatsViewChanged = errors.New("statistics view membership or access changed")

func (s *statementSource) readError(ctx context.Context, timeout functionTimeout, err error, operation string) *funcapi.FunctionResponse {
	if ctx.Err() == nil {
		qualified := s.view.qualifiedView()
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

// Both the ranked preview and the full lookup verify membership and access in the same statement that reads the text.
func (s *statementSource) verifiedRowsSQL(inner, textExpr, previewOnly string) string {
	plansCTE, plansJoin, plansCount := s.recorded.listingCount()
	return verifiedStatsReadSQL + ", " + monitorRolesCTE + plansCTE + ` SELECT s."rowId", p.text, s."database", s."user", pg_catalog.octet_length(s."query"),
		` + planRoleDecisionSQL(s.version, s.planAll) + `,
		s."roleOID", s."databaseOID", s."startupName", verified.ok, s."unsupportedEncoding", ` + previewOnly + `, ` + plansCount + `,
		s."statementDBID", s."queryID"
		FROM verified LEFT JOIN (` + inner + `) s ON verified.ok LEFT JOIN monitor m ON true` + plansJoin + `
		CROSS JOIN LATERAL (SELECT CASE WHEN s."databaseOID" IS NOT NULL AND s."unsupportedEncoding" IS NULL THEN ` + textExpr + ` END AS text) p`
}

func (s *statementSource) readStatements(ctx context.Context, query string, lookupArgs ...any) ([]planStatement, error) {
	args := append([]any{s.view.extensionOID, s.view.viewOID}, lookupArgs...)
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
		var sourceBytes, recordedPlans sql.NullInt64
		var decision planRoleDecision
		var roleOID, databaseOID, statementDBID sql.Null[uint32]
		var queryID sql.NullInt64
		err := rows.Scan(&id, &text, &database, &user, &sourceBytes, &decision, &roleOID, &databaseOID, &startupName,
			&verified, &unsupportedEncoding, &partial, &recordedPlans, &statementDBID, &queryID)
		if err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !id.Valid { // The verified view has no matching statement.
			continue
		}
		stmt := planStatement{
			rowID:       id.String,
			text:        text.String,
			database:    database.String,
			databaseOID: databaseOID.V,
			startupName: startupName.String,
			roleName:    user.String,
			roleOID:     roleOID.V,
			identity: statementIdentity{
				databaseOID: statementDBID.V,
				roleOID:     roleOID.V,
				queryID:     queryID.Int64,
			},
			rolePreview: decision,
			previewOnly: partial.Bool,
			sourceBytes: sourceBytes.Int64,
		}
		// Recorded plans are shown only with the statement text they belong to.
		if stmt.databaseOID != 0 && !unsupportedEncoding.Valid && stmt.text != insufficientPrivilegeText {
			stmt.recordedPlans = recordedPlans.Int64
		}
		switch {
		case stmt.databaseOID == 0:
			stmt.refusal = reasonNoDatabase
		case unsupportedEncoding.String == "SQL_ASCII":
			stmt.refusal = reasonSQLASCII
		case unsupportedEncoding.Valid:
			stmt.refusal = fmt.Sprintf("pg_stat_monitor recorded its text in %s, which differs from the listing database encoding", unsupportedEncoding.String)
		default:
			if err := s.check(ctx, &stmt); err != nil {
				return nil, err
			}
		}
		found = append(found, stmt)
	}
	return found, rows.Err()
}

// Reasons a statement is not explained. They are shown to the operator.
const (
	reasonUnreadable   = "Netdata could not read the statement text (an unterminated quote or comment, or junk after a number)"
	reasonStructure    = "Netdata could not identify the query commands"
	reasonMultiple     = "the text holds more than one statement"
	reasonModifiesData = "it modifies data"
	reasonLocksRows    = "it locks rows (FOR UPDATE or FOR SHARE)"
	reasonCreatesTable = "it creates a table (SELECT INTO)"
	reasonNotRead      = "only SELECT, VALUES, TABLE and WITH statements are explained"
)

// statementRefusalReason returns the operator text for a statement refusal, or "" when the statement may be explained.
func statementRefusalReason(refusal sqlcheck.Refusal) string {
	switch refusal {
	case sqlcheck.RefusalUnreadable:
		return reasonUnreadable
	case sqlcheck.RefusalStructure:
		return reasonStructure
	case sqlcheck.RefusalMultiple:
		return reasonMultiple
	case sqlcheck.RefusalModifiesData:
		return reasonModifiesData
	case sqlcheck.RefusalLocksRows:
		return reasonLocksRows
	case sqlcheck.RefusalCreatesTable:
		return reasonCreatesTable
	case sqlcheck.RefusalNotRead:
		return reasonNotRead
	default:
		return ""
	}
}

func (s *statementSource) check(ctx context.Context, stmt *planStatement) error {
	var err error
	switch {
	case stmt.text == insufficientPrivilegeText:
		stmt.refusal = reasonHiddenText
		return nil
	case s.maxTextLen > 0 && stmt.sourceBytes > int64(s.maxTextLen-utf8.UTFMax):
		// pg_stat_monitor cuts text on a character boundary.
		stmt.refusal = reasonTruncated
		return nil
	case stmt.previewOnly:
		var refusal sqlcheck.Refusal
		stmt.command, refusal, err = sqlcheck.CheckPrefix(ctx, stmt.text)
		stmt.refusal = statementRefusalReason(refusal)
	default:
		var checked sqlcheck.Result
		checked, err = sqlcheck.Check(ctx, stmt.text)
		stmt.command = checked.Command
		stmt.refusal = statementRefusalReason(checked.Refusal)
		if checked.Refusal == sqlcheck.RefusalNone {
			stmt.planSQL = checked.Text
			stmt.squashedList = checked.SquashedList
		}
	}
	if stmt.refusal == "" && stmt.roleOID == 0 {
		stmt.refusal = reasonMissingPlanRole
	}
	return err
}
