// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/sqlcheck"
)

// insufficientPrivilegeText is what the statistics views show instead of another role's statement text.
const insufficientPrivilegeText = "<insufficient privilege>"

// viewStatement is a statement of the statistics view that a plan request can name.
type viewStatement struct {
	rowID        string // the top-queries Row ID, or for a chart its database, role and query ID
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
	refusal      string // text, database, provenance or missing-role refusal, independent of the role preview
	// recordedPlans counts the plan IDs the provider recorded for the statement, 0 when its text is unavailable.
	recordedPlans int64
	identity      CaptureStatement
	calls         int64
	totalTime     float64 // milliseconds
	own           bool    // its text starts with StatementMarker: Netdata's own statement
	// queryPlanRowID is the Row ID that Query Plan lists the statement by: rowID, or for a chart, see
	// queryPlanRowIDColumn.
	queryPlanRowID string
}

// A provider row is a Top Queries row. A chart combines applications and clients of one statement.
type statementGrouping int

const (
	groupByRowID statementGrouping = iota
	groupByChartIdentity
)

// These public columns share their SQL definitions with Top Queries.
var sharedStatementColumns = []string{"rowId", "query", "database", "user", "calls", "totalTime"}

// rankedStatements returns the statements with the largest total execution time.
func (s *statsViewReader) rankedStatements(ctx context.Context, limit int) ([]viewStatement, error) {
	inner := rankStatementsSQL(s.statementsQuery, "totalTime", limit)
	preview := fmt.Sprintf(`pg_catalog.left(s."query", %d)`, maxQueryTextLength)
	// Compare lengths on the server, before client encoding conversion.
	textCut := `pg_catalog.octet_length(p.text) < pg_catalog.octet_length(s."query")`
	query := s.verifiedStatementsSQL(inner, preview, textCut)
	return s.readStatements(ctx, query+` ORDER BY s."totalTime" DESC NULLS LAST`)
}

// statementsByID returns the current full rows from the same verified view read as the ranking.
func (s *statsViewReader) statementsByID(ctx context.Context, ids []string) (map[string]viewStatement, error) {
	inner := `SELECT * FROM (` + s.statementsQuery + `) s WHERE s."rowId" = ANY($3::pg_catalog.text[])`
	rows, err := s.readStatements(ctx, s.verifiedStatementsSQL(inner, `s."query"`, "false"), ids)
	if err != nil {
		return nil, err
	}
	found := make(map[string]viewStatement, len(rows))
	for _, row := range rows {
		found[row.rowID] = row
	}
	return found, nil
}

// currentStatement reads one statement by its Row ID, with the complete checked text, or reports that the view no
// longer has it.
func (s *statsViewReader) currentStatement(ctx context.Context, rowID string) (viewStatement, *funcapi.FunctionResponse) {
	rows, err := s.statementsByID(ctx, []string{rowID})
	if err != nil {
		return viewStatement{}, s.readError(ctx, err, "failed to look up the statement")
	}
	stmt, ok := rows[rowID]
	if !ok {
		return viewStatement{}, funcapi.ErrorResponse(404,
			"the statement is no longer in %s. Request info again to refresh the statement choices.", s.view.name)
	}
	return stmt, nil
}

var errStatsViewChanged = errors.New("statistics view membership or access changed")

func (s *statsViewReader) readError(ctx context.Context, err error, operation string) *funcapi.FunctionResponse {
	if ctx.Err() == nil {
		qualified := s.view.qualifiedView()
		if errors.Is(err, errStatsViewChanged) {
			current, err := readStatsViewIdentity(ctx, s.tx)
			if err != nil {
				if resp := s.timeout.interruption(ctx, err); resp != nil {
					return resp
				}
			} else if resp := current.refusal(); resp != nil {
				return resp
			}
			return funcapi.ErrorResponse(503, "The statistics view changed during the request. Check extension membership and view-level SELECT on %s, then retry", qualified)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			switch pgErr.Code {
			case sqlStateCharacterNotInRepertoire, sqlStateUntranslatableCharacter:
				return funcapi.ErrorResponse(503, "PostgreSQL could not return data from %s because of a character encoding error (SQLSTATE %s). %s",
					qualified, pgErr.Code, pgErr.Message)
			case sqlStateInsufficientPrivilege:
				return funcapi.ErrorResponse(503, "Cannot read %s. Check schema USAGE and view-level SELECT. PostgreSQL reported: %s", qualified, pgErr.Message)
			case sqlStateObjectNotInPrerequisiteState:
				return funcapi.ErrorResponse(503, "The statistics view %s is unavailable. %s", qualified, pgErr.Message)
			}
		}
	}
	return s.timeout.queryError(ctx, err, "%s", operation)
}

// Both the ranked preview and the full lookup verify membership and access in the same statement that reads the text.
func (s *statsViewReader) verifiedStatementsSQL(inner, textExpr, previewOnly string) string {
	plansCTE, plansJoin, plansCount := s.recorded.planCountSQL()
	return verifiedStatsReadSQL + ", " + monitorRolesCTE + plansCTE + ` SELECT s."rowId", p.text, s."database", s."user", pg_catalog.octet_length(s."query"),
		` + planRoleDecisionSQL(s.version, s.planAll) + `,
		s."datallowconn" AND pg_catalog.has_database_privilege(m.login_oid, s."databaseOID", 'CONNECT'),
		s."roleOID", s."databaseOID", s."startupName", verified.ok, s."unsupportedEncoding", ` + previewOnly + `, ` + plansCount + `,
		s."statementDBID", s."queryID", s."calls", s."totalTime", COALESCE(` + OwnStatementSQL(`s."query"`) + `, false),
		s."queryPlanRowId"
		FROM verified LEFT JOIN (` + inner + `) s ON verified.ok LEFT JOIN monitor m ON true` + plansJoin + `
		CROSS JOIN LATERAL (SELECT CASE WHEN s."databaseOID" IS NOT NULL AND s."unsupportedEncoding" IS NULL THEN ` + textExpr + ` END AS text) p`
}

func (s *statsViewReader) readStatements(ctx context.Context, query string, lookupArgs ...any) ([]viewStatement, error) {
	args := append([]any{s.view.extensionOID, s.view.viewOID}, lookupArgs...)
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var found []viewStatement
	for rows.Next() {
		var id, text, database, startupName, user, unsupportedEncoding sql.NullString
		var partial, canConnect sql.NullBool
		var verified bool
		var sourceBytes, recordedPlans sql.NullInt64
		var decision planRoleDecision
		var roleOID, databaseOID, statementDBID sql.Null[uint32]
		var queryID, calls sql.NullInt64
		var totalTime sql.NullFloat64
		var own sql.NullBool
		var queryPlanRowID sql.NullString
		err := rows.Scan(&id, &text, &database, &user, &sourceBytes, &decision, &canConnect, &roleOID, &databaseOID, &startupName,
			&verified, &unsupportedEncoding, &partial, &recordedPlans, &statementDBID, &queryID, &calls, &totalTime, &own,
			&queryPlanRowID)
		if err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !id.Valid { // The verified view has no matching statement.
			continue
		}
		stmt := viewStatement{
			rowID:       id.String,
			text:        text.String,
			database:    database.String,
			databaseOID: databaseOID.V,
			startupName: startupName.String,
			roleName:    user.String,
			roleOID:     roleOID.V,
			identity: CaptureStatement{
				DatabaseOID: statementDBID.V,
				RoleOID:     roleOID.V,
				QueryID:     queryID.Int64,
			},
			rolePreview:    decision,
			previewOnly:    partial.Bool,
			sourceBytes:    sourceBytes.Int64,
			calls:          calls.Int64,
			totalTime:      totalTime.Float64,
			own:            own.Bool,
			queryPlanRowID: queryPlanRowID.String,
		}
		if reason := unusableTextReason(&stmt, unsupportedEncoding); reason != "" {
			stmt.refusal = reason
		} else {
			// Recorded plans are shown only with the statement text they belong to.
			stmt.recordedPlans = recordedPlans.Int64
			if err := s.classifyText(ctx, &stmt); err != nil {
				return nil, err
			}
			// Only a generic estimate needs a new session. Recorded plans stay readable here.
			if stmt.refusal == "" && canConnect.Valid && !canConnect.Bool {
				stmt.refusal = reasonCannotConnect
			}
		}
		found = append(found, stmt)
	}
	return found, rows.Err()
}

// unusableTextReason returns why the provider's text of the statement cannot be used, or "" when it can.
func unusableTextReason(stmt *viewStatement, unsupportedEncoding sql.NullString) string {
	switch {
	case stmt.databaseOID == 0:
		return reasonNoDatabase
	case unsupportedEncoding.String == "SQL_ASCII":
		return reasonSQLASCII
	case unsupportedEncoding.Valid:
		return fmt.Sprintf(reasonEncodingFormat, unsupportedEncoding.String)
	case stmt.text == insufficientPrivilegeText:
		return reasonHiddenText
	default:
		return ""
	}
}

// classifyText checks usable provider text: whether it is complete and Netdata can explain it.
func (s *statsViewReader) classifyText(ctx context.Context, stmt *viewStatement) error {
	var err error
	switch {
	case s.maxTextLen > 0 && stmt.sourceBytes > int64(s.maxTextLen-utf8.UTFMax):
		// pg_stat_monitor cuts text on a character boundary. The kept prefix can still show that Netdata never
		// explains the statement, which is the more lasting reason.
		var refusal sqlcheck.Refusal
		stmt.command, refusal, err = sqlcheck.CheckPrefix(ctx, stmt.text)
		stmt.refusal = cmp.Or(statementRefusalReason(refusal), reasonTruncated)
		return err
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

// ROWS FROM zips the chart identity arrays before aggregation. PostgreSQL's multi-array unnest is unqualified only.
const captureIdentityJoin = `JOIN ROWS FROM (pg_catalog.unnest($3::pg_catalog.text[]), pg_catalog.unnest($4::pg_catalog.text[]),
    pg_catalog.unnest($5::pg_catalog.text[])) AS k(dbid, userid, queryid)
    ON s.dbid OPERATOR(pg_catalog.=) k.dbid::pg_catalog.oid
    AND s.userid OPERATOR(pg_catalog.=) k.userid::pg_catalog.oid
    AND s.queryid OPERATOR(pg_catalog.=) k.queryid::pg_catalog.int8`

// statementsByIdentity reads one statement per chart across its eligible provider rows.
func (s *statsViewReader) statementsByIdentity(
	ctx context.Context,
	ids []CaptureStatement,
) (map[CaptureStatement]viewStatement, error) {
	dbids, roles, queryIDs := make([]string, len(ids)), make([]string, len(ids)), make([]string, len(ids))
	for i, id := range ids {
		dbids[i] = strconv.FormatUint(uint64(id.DatabaseOID), 10)
		roles[i] = strconv.FormatUint(uint64(id.RoleOID), 10)
		queryIDs[i] = strconv.FormatInt(id.QueryID, 10)
	}
	query := s.verifiedStatementsSQL(s.statementsQuery, `s."query"`, "false")
	rows, err := s.readStatements(ctx, query, dbids, roles, queryIDs)
	if err != nil {
		return nil, err
	}
	found := make(map[CaptureStatement]viewStatement, len(rows))
	for _, row := range rows {
		found[row.identity] = row
	}
	return found, nil
}
