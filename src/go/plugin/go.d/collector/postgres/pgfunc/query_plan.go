// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const (
	queryPlanMethodID = "query-plan"
	paramStatement    = "statement"
	// preparedPlanName names the prepared statement of a plan session; the session ends with the request.
	preparedPlanName = "netdata_query_plan"
	// maxLabelLength bounds the statement text shown in a selector option.
	maxLabelLength = 160
)

const queryPlanHelp = "Estimated generic plan of a statement from the query statistics view: the plan PostgreSQL " +
	"would choose now for unknown parameter values, without running the statement. Executions can use other plans."

func queryPlanFunctionConfig() funcapi.FunctionConfig {
	return funcapi.FunctionConfig{
		ID:             queryPlanMethodID,
		Name:           "Query Plan",
		UpdateEvery:    60,
		Help:           queryPlanHelp,
		RequireCloud:   true,
		RawRequest:     true,
		ManagedInfo:    true,
		RequiredParams: []funcapi.ParamConfig{statementParam(nil)},
	}
}

func statementParam(options []funcapi.ParamOption) funcapi.ParamConfig {
	return funcapi.ParamConfig{
		ID:   paramStatement,
		Name: "Statement",
		Help: "Supply a nonempty statement ID, or omit the statement field to select the first eligible read statement in the ranked list, ordered by total execution time. " +
			"The selector lists up to functions.top_queries.limit ranked statements, plus the displayed statement if it falls outside that list.",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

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

var _ funcapi.RawMethodHandler = (*funcQueryPlan)(nil)

// funcQueryPlan handles the "query-plan" function: the estimated generic plan of one statement.
type funcQueryPlan struct {
	router *router
}

func newFuncQueryPlan(r *router) *funcQueryPlan {
	return &funcQueryPlan{
		router: r,
	}
}

func (f *funcQueryPlan) MethodParams(context.Context, string) ([]funcapi.ParamConfig, error) {
	return nil, nil
}

func (f *funcQueryPlan) Handle(context.Context, string, funcapi.ResolvedParams) *funcapi.FunctionResponse {
	return funcapi.InternalErrorResponse("%s takes raw requests only", queryPlanMethodID)
}

func (f *funcQueryPlan) Cleanup(context.Context) {}

// HandleRaw answers an info request with the statement selector, and a data request with the plan of the selected
// statement, or of the first explainable one when the request omits the statement.
func (f *funcQueryPlan) HandleRaw(ctx context.Context, req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	if f.router.cfg.Functions.QueryPlan.Disabled {
		return funcapi.UnavailableResponse("query-plan function is disabled (functions.query_plan.disabled)")
	}
	params, err := funcapi.ParseRawParams(req)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid request: %v", err)
	}
	requested, err := params.String(paramStatement)
	if err != nil {
		return funcapi.ErrorResponse(400, "invalid %s: %v", paramStatement, err)
	}

	var rowID string
	if !req.Info && params.Has(paramStatement) {
		var ok bool
		if rowID, ok = requestedRowID(requested); !ok {
			return funcapi.ErrorResponse(400, "invalid %s: not a statement ID", paramStatement)
		}
	}

	timeout := f.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	target, resp := f.findTarget(ctx, timeout, req.Info, rowID)
	if resp != nil {
		return resp
	}
	if req.Info {
		resp = &funcapi.FunctionResponse{Status: 200, Help: queryPlanHelp}
	} else {
		resp = f.explain(ctx, timeout, target)
		if resp.Status != 200 {
			return resp
		}
	}
	resp.RequiredParams = target.selector()
	return resp
}

// planTarget holds the ranked previews and, for a data request, the statement to plan.
type planTarget struct {
	ranked          []funcapi.ParamOption
	stmt            *planStatement
	listedOnMetrics bool
}

// The dashboard replaces its options on every successful response and needs the displayed ID for its next refresh.
func (t planTarget) selector() []funcapi.ParamConfig {
	options := t.ranked
	if t.stmt != nil {
		displayed := t.stmt.option("") // The target authorized and planned this statement.
		i := slices.IndexFunc(options, func(opt funcapi.ParamOption) bool { return opt.ID == displayed.ID })
		if i >= 0 {
			options[i] = displayed
		} else {
			options = append(options, displayed)
		}
	}
	return []funcapi.ParamConfig{statementParam(options)}
}

// findTarget reads the server version, the statement selector and, for a data request, the requested statement. It
// releases its connection before returning, so a plan request holds one connection at a time.
func (f *funcQueryPlan) findTarget(
	ctx context.Context,
	timeout functionTimeout,
	info bool,
	rowID string,
) (*planTarget, *funcapi.FunctionResponse) {
	read, resp := f.router.beginStatsRead(ctx, timeout)
	if resp != nil {
		return nil, resp
	}
	defer read.close()

	var version int
	var encoding string
	err := read.tx.QueryRowContext(ctx, `SELECT current_setting('server_version_num'), current_setting('server_encoding')`).Scan(&version, &encoding)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "failed to read the listing server version and encoding")
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return nil, resp
	}

	if encoding == "SQL_ASCII" {
		return nil, funcapi.UnavailableResponse("Query Plan requires a listing database with a declared character encoding. The listing database uses SQL_ASCII.")
	}
	source, resp := f.statementSource(ctx, read.tx, timeout, version)
	if resp != nil {
		return nil, resp
	}
	listed, err := source.top(ctx, f.router.cfg.topQueriesLimit())
	if err != nil {
		return nil, source.readError(ctx, timeout, err, "failed to list statements")
	}
	target := &planTarget{ranked: make([]funcapi.ParamOption, len(listed)), listedOnMetrics: read.usingMetrics}
	for i, s := range listed {
		target.ranked[i] = s.option(s.listingReason())
	}
	if !info {
		target.stmt, resp = target.selectStatement(ctx, timeout, source, listed, rowID)
		if resp != nil {
			return nil, resp
		}
	}
	return target, nil
}

func unsupportedPlanVersion(version int) *funcapi.FunctionResponse {
	if version >= pgVersion12 {
		return nil
	}
	return funcapi.UnavailableResponse(fmt.Sprintf(
		"query plans need PostgreSQL 12 or later; this server runs PostgreSQL %d", version/10000))
}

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

func (s planStatement) option(reason string) funcapi.ParamOption {
	return funcapi.ParamOption{
		ID:       statementOptionID(s.id),
		Name:     s.label(reason),
		Disabled: reason != "",
	}
}

// statementOptionID encodes a top-queries Row ID as a selector option ID. Row IDs hold spaces, and the Agent splits
// the arguments of a function call on spaces.
func statementOptionID(rowID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(rowID))
}

// requestedRowID returns the Row ID a request names: an option ID, or a top-queries Row ID as is.
func requestedRowID(requested string) (string, bool) {
	rowID := requested
	if !strings.HasPrefix(rowID, "[") {
		decoded, err := base64.RawURLEncoding.DecodeString(requested)
		if err != nil {
			return "", false
		}
		rowID = string(decoded)
	}
	return rowID, strings.HasPrefix(rowID, "[") && json.Valid([]byte(rowID))
}

func (s planStatement) listingReason() string {
	if s.reason != "" {
		return s.reason
	}
	return s.rolePreview.reason()
}

// The label reads "database · user · statement", with the statement on one line and shortened. A statement
// Netdata does not explain shows its command keyword and the reason instead.
func (s planStatement) label(reason string) string {
	if reason != "" {
		// Only the command keyword: pg_stat_statements keeps the literals of utility statements, such as
		// CREATE ROLE ... PASSWORD, and the reason is all the operator can act on.
		command := s.check.command
		if command == "" || reason == reasonHiddenText {
			command = "statement"
		}
		return fmt.Sprintf("%s · %s · %s (not explained: %s)", orUnknown(s.database), orUnknown(s.user), command,
			reason)
	}
	if s.previewOnly {
		command := s.check.command
		if command == "" {
			command = "statement"
		}
		return fmt.Sprintf("%s · %s · %s · %s (full text checked on selection)", orUnknown(s.database), orUnknown(s.user), command, s.id)
	}
	// A direct lookup can return the full statement. Bound the text before normalizing whitespace.
	preview := strmutil.TruncateText(s.text, maxQueryTextLength)
	text := strmutil.TruncateText(strings.Join(strings.Fields(preview), " "), maxLabelLength)
	return fmt.Sprintf("%s · %s · %s", orUnknown(s.database), orUnknown(s.user), text)
}

func orUnknown(name string) string {
	if name == "" {
		return "unknown"
	}
	return name
}

// selectStatement resolves an explicit ID or finds the first eligible statement in the ranking.
func (t *planTarget) selectStatement(
	ctx context.Context,
	timeout functionTimeout,
	source *statementSource,
	listed []planStatement,
	rowID string,
) (*planStatement, *funcapi.FunctionResponse) {
	if rowID != "" {
		return source.requestedStatement(ctx, timeout, listed, rowID)
	}
	// Fetch the first provisional row alone so a successful lookup needs no speculative reads.
	var budget int64
	for i := 0; i < len(listed); {
		if listed[i].listingReason() != "" {
			i++
			continue
		}
		if !listed[i].previewOnly {
			return &listed[i], nil
		}
		ids, end := fullReadBatch(listed, i, budget)
		full, err := source.byIDs(ctx, ids)
		if err != nil {
			return nil, source.readError(ctx, timeout, err, "failed to look up ranked statements")
		}
		var winner *planStatement
		for ; i < end; i++ {
			if listed[i].listingReason() != "" {
				continue
			}
			stmt, ok := full[listed[i].id]
			if !ok {
				t.ranked[i] = listed[i].option("it is no longer in the statistics view")
				continue
			}
			reason := stmt.listingReason()
			t.ranked[i] = stmt.option(reason)
			if winner == nil && reason == "" {
				winner = &stmt
			}
		}
		if winner != nil {
			return winner, nil
		}
		budget = 256 << 10 // target source-text bytes per subsequent lookup
	}
	return nil, funcapi.ErrorResponse(404, "the ranked list from %s contains no statement Netdata can explain", source.src.name)
}

// fullReadBatch starts with a provisional row, even when it exceeds the budget. A complete
// eligible row ends the search window because no lower-ranked candidate could win.
func fullReadBatch(listed []planStatement, start int, budget int64) ([]string, int) {
	ids := []string{listed[start].id}
	remaining := budget - listed[start].sourceBytes
	end := start + 1
	for ; remaining > 0 && end < len(listed); end++ {
		row := &listed[end]
		if row.listingReason() != "" {
			continue
		}
		if !row.previewOnly || row.sourceBytes > remaining {
			break
		}
		ids = append(ids, row.id)
		remaining -= row.sourceBytes
	}
	return ids, end
}

func (s *statementSource) requestedStatement(
	ctx context.Context,
	timeout functionTimeout,
	listed []planStatement,
	id string,
) (*planStatement, *funcapi.FunctionResponse) {
	var stmt planStatement
	i := slices.IndexFunc(listed, func(stmt planStatement) bool { return stmt.id == id })
	if i >= 0 && (!listed[i].previewOnly || listed[i].reason != "") {
		stmt = listed[i]
	} else {
		rows, err := s.byIDs(ctx, []string{id})
		if err != nil {
			return nil, s.readError(ctx, timeout, err, "failed to look up the statement")
		}
		var ok bool
		if stmt, ok = rows[id]; !ok {
			return nil, funcapi.ErrorResponse(404,
				"the statement is no longer in %s. Request info again to refresh the statement choices.", s.src.name)
		}
	}
	if stmt.reason != "" {
		return nil, funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", stmt.reason)
	}
	return &stmt, nil
}

// explain plans the statement on a private connection to its database, inside a read-only transaction.
//
// The simple query protocol runs every statement of a text, and GENERIC_PLAN needs it. So the server checks that
// the text is one statement first: PostgreSQL 16+ parse PREPARE of it without running it, and 12-15 run PREPARE,
// both over the extended protocol, which rejects a text holding several statements.
func (f *funcQueryPlan) explain(
	ctx context.Context,
	timeout functionTimeout,
	target *planTarget,
) *funcapi.FunctionResponse {
	checkAdmission := func() *funcapi.FunctionResponse {
		if resp := timeout.interruption(ctx, nil); resp != nil {
			return resp
		}
		if target.listedOnMetrics || !f.router.deps.PlanConnAllowed() {
			return funcapi.ErrorResponse(503, "Query Plan is reserving the connection for metrics collection. Retry when a separate connection is available.")
		}
		return nil
	}
	if resp := checkAdmission(); resp != nil {
		return resp
	}
	stmt := target.stmt
	conn, err := f.router.deps.ConnectDatabase(ctx, stmt.startupName)
	if err != nil {
		return timeout.targetAcquisitionError(ctx, err, stmt.database, "failed to connect to database")
	}
	defer func() { _ = conn.Close(ctx) }()

	// Authorization needs a fresh role-catalog snapshot after reading the connection settings.
	if _, err := conn.SimpleQuery(ctx, "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"); err != nil {
		return timeout.targetAcquisitionError(ctx, err, stmt.database, "failed to start a read-only transaction on database")
	}
	// A transaction pooler may have waited for a backend while metrics started sharing.
	if resp := checkAdmission(); resp != nil {
		return resp
	}
	if _, err := conn.SimpleQuery(ctx, planClientEncodingSQL); err != nil {
		return timeout.queryError(ctx, err, "setting the planning connection's client encoding")
	}
	// Verify the database route and capture the original search_path before changing session settings.
	startup, err := conn.QueryRow(ctx, planStartupSQL)
	if err != nil {
		return timeout.verificationError(ctx, err, "failed to verify the planning connection for database %q (OID %d)", stmt.database, stmt.databaseOID)
	}
	if len(startup) != 7 || startup[2] == "" || startup[3] == "" || startup[4] == "" || startup[5] == "" || startup[6] == "" {
		return funcapi.ErrorResponse(503, "incomplete startup information on the planning connection for database %q (OID %d)", stmt.database, stmt.databaseOID)
	}
	targetDatabase, targetOID := startup[4], startup[5]
	if targetOID != strconv.FormatUint(uint64(stmt.databaseOID), 10) {
		return funcapi.ErrorResponse(503, "expected database %q (OID %d) but the planning connection reached %q (OID %s)",
			stmt.database, stmt.databaseOID, targetDatabase, targetOID)
	}
	// A shared catalog name may render differently in two database encodings. Keep its listing
	// label unless the database was renamed or only the target can supply a UTF8 label.
	if startup[6] != hex.EncodeToString([]byte(stmt.startupName)) || !utf8.ValidString(stmt.database) {
		stmt.database = targetDatabase
	}
	version, err := strconv.Atoi(startup[0])
	if err != nil {
		return funcapi.InternalErrorResponse("invalid plan server version %q", startup[0])
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return resp
	}
	if _, err := conn.SimpleQuery(ctx, catalogSearchPathSQL); err != nil {
		return timeout.queryError(ctx, err, "failed to set the plan connection's catalog search path")
	}
	if resp := authorizePlanRole(ctx, conn, timeout, version, f.router.cfg.Functions.QueryPlan.PlanAllStatements, stmt); resp != nil {
		return resp
	}
	startupPath := planSearchPath{value: startup[1], source: startup[2]}
	path, resp := statementSearchPath(ctx, conn, timeout, stmt, version, startupPath, startup[3])
	if resp != nil {
		return resp
	}
	budget := timeout.value.Milliseconds()
	_, err = conn.Query(ctx, planSessionSQL,
		strconv.FormatInt(max(budget, 1), 10), strconv.FormatInt(max(budget/2, 1), 10), path.value)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to configure the plan session")
	}

	schemas, err := conn.QueryRow(ctx, effectiveSchemasSQL)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to read the plan session's effective schemas")
	}
	if len(schemas) != 1 || schemas[0] == "" {
		return funcapi.InternalErrorResponse("could not determine the plan session's effective schemas")
	}

	prepare := "PREPARE " + preparedPlanName + " AS " + stmt.check.text
	var out []string
	if version >= pgVersion16 {
		if err := conn.Parse(ctx, prepare); err != nil {
			return planError(ctx, timeout, err, "failed to parse the statement")
		}
		out, err = conn.SimpleQuery(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) "+stmt.check.text)
	} else {
		out, err = explainPrepared(ctx, conn, prepare)
	}
	if err != nil {
		return planError(ctx, timeout, err, "failed to plan the statement")
	}
	if len(out) != 1 {
		return funcapi.InternalErrorResponse("EXPLAIN returned %d rows, want 1", len(out))
	}
	plan, err := parseExplainJSON([]byte(out[0]))
	if err != nil {
		return funcapi.InternalErrorResponse("%v", err)
	}
	if reason := plan.refusalReason(version); reason != "" {
		return funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", reason)
	}

	// A transaction pooler can release the backend as soon as ROLLBACK succeeds.
	// Remove the named SQL statement while still pinned. Native EXPLAIN uses an unnamed protocol statement.
	if version < pgVersion16 {
		if _, err := conn.SimpleQuery(ctx, "DEALLOCATE "+preparedPlanName); err != nil {
			return timeout.queryError(ctx, err, "deallocating the plan statement")
		}
	}
	if _, err := conn.SimpleQuery(ctx, "ROLLBACK"); err != nil {
		return timeout.queryError(ctx, err, "ending the plan transaction")
	}

	cs := planColumnSet()
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              planHelp(version, stmt, startup[3], path, schemas[0], plan),
		Columns:           cs.BuildColumns(),
		Data:              planData(planRows(plan.root)),
		DefaultSortColumn: "rowId",
	}
}

// planSessionSQL configures the plan transaction: the statement and lock timeouts in milliseconds, the statement's
// search_path, the string syntax the statement check assumes, and generic plans for prepared statements.
const planSessionSQL = `SELECT pg_catalog.set_config('statement_timeout', $1, true), pg_catalog.set_config('lock_timeout', $2, true), ` +
	`pg_catalog.set_config('standard_conforming_strings', 'on', true), pg_catalog.set_config('search_path', $3, true), ` +
	`pg_catalog.set_config('plan_cache_mode', 'force_generic_plan', true)`

// The statement's search_path is active here.
const preparedParamsSQL = `SELECT pg_catalog.cardinality(parameter_types) FROM pg_catalog.pg_prepared_statements
WHERE name OPERATOR(pg_catalog.=) $1::pg_catalog.text`

// explainPrepared plans a prepared statement with NULL arguments; plan_cache_mode keeps them out of the plan.
func explainPrepared(ctx context.Context, conn PlanConn, prepare string) ([]string, error) {
	if _, err := conn.Query(ctx, prepare); err != nil {
		return nil, err
	}
	out, err := conn.Query(ctx, preparedParamsSQL, preparedPlanName)
	if err != nil {
		return nil, err
	}
	if len(out) != 1 {
		return nil, fmt.Errorf("prepared statement %s not found", preparedPlanName)
	}
	params, err := strconv.Atoi(out[0])
	if err != nil {
		return nil, fmt.Errorf("parsing the parameter count %q: %v", out[0], err)
	}
	execute := "EXECUTE " + preparedPlanName
	if params > 0 {
		execute += "(" + strings.Repeat("NULL, ", params-1) + "NULL)"
	}
	out, err = conn.Query(ctx, "EXPLAIN (FORMAT JSON, VERBOSE, SETTINGS) "+execute)
	var pgErr *pgconn.PgError
	if params > 0 && errors.As(err, &pgErr) && pgErr.SchemaName != "" && pgErr.DataTypeName != "" &&
		(pgErr.Code == "23502" || pgErr.Code == "23514") {
		return nil, fmt.Errorf("%w: %w", errLegacyPlanConstraint, err)
	}
	return out, err
}

// Legacy EXPLAIN EXECUTE can fail a domain constraint when it supplies NULL for a parameter.
var errLegacyPlanConstraint = errors.New("PostgreSQL reported a domain constraint while planning with NULL parameter values")

// An unverifiable target is unavailable. Preserve the shared cancellation and timeout responses.
func (t functionTimeout) verificationError(ctx context.Context, err error, format string, args ...any) *funcapi.FunctionResponse {
	resp := t.queryError(ctx, err, format, args...)
	if resp.Status == 500 {
		resp.Status = 503
	}
	return resp
}

// SQLSTATE codes a plan request maps to its own statuses.
const (
	sqlStateTooManyConnections = "53300"
	sqlStateLockNotAvailable   = "55P03"
	sqlStateUnknownDatabase    = "3D000"
)

// planError maps a failed PREPARE or EXPLAIN of the statement: statement and privilege errors are the statement's
// (400), and a lock wait past lock_timeout is a busy table (503). Other errors follow queryError.
func planError(
	ctx context.Context,
	timeout functionTimeout,
	err error,
	format string,
	args ...any,
) *funcapi.FunctionResponse {
	var pgErr *pgconn.PgError
	if ctx.Err() != nil || !errors.As(err, &pgErr) {
		return timeout.queryError(ctx, err, format, args...)
	}
	switch {
	case errors.Is(err, errLegacyPlanConstraint):
		return funcapi.ErrorResponse(400, "%s: %s", errLegacyPlanConstraint, pgErr.Message)
	case pgErr.Code == sqlStateLockNotAvailable:
		return funcapi.ErrorResponse(503,
			"a table the statement reads is locked, for example by a schema change; try again later")
	case strings.HasPrefix(pgErr.Code, "42"), pgErr.Code == sqlStateUnknownDatabase:
		return funcapi.ErrorResponse(400, "PostgreSQL cannot plan the statement from its text: %s", pgErr.Message)
	}
	return timeout.queryError(ctx, err, format, args...)
}

// A transaction pooler may acquire the real backend only when it receives BEGIN.
func (t functionTimeout) targetAcquisitionError(ctx context.Context, err error, database, operation string) *funcapi.FunctionResponse {
	cause := err
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		// pgx joins failed endpoint attempts in order. Classify the last and keep the full diagnostic.
		var attempts interface{ Unwrap() []error }
		if errors.As(connectErr.Unwrap(), &attempts) {
			if all := attempts.Unwrap(); len(all) > 0 {
				cause = all[len(all)-1]
			}
		}
	}
	if resp := t.interruption(ctx, cause); resp != nil {
		return resp
	}
	var pgErr *pgconn.PgError
	if errors.As(cause, &pgErr) && pgErr.Code == sqlStateTooManyConnections {
		return funcapi.ErrorResponse(503, "the server refused a connection to database %q because of a "+
			"connection limit; a query plan needs one connection besides the metrics connection", database)
	}
	return funcapi.InternalErrorResponse("%s %q: %v", operation, database, err)
}

// planHelp describes the plan: what it is, the statement, and what it was planned with.
func planHelp(version int, stmt *planStatement, planningRole string, path planSearchPath, schemas string, plan *explainPlan) string {
	route := "EXPLAIN (GENERIC_PLAN)"
	if version < pgVersion16 {
		route = "PREPARE with plan_cache_mode = force_generic_plan"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s For placeholders such as $1, PostgreSQL infers the type from the recorded SQL. "+
		"A different type in the original statement can change the comparison operator and whether PostgreSQL uses an index. "+
		"Planned with %s on PostgreSQL %d.\n\n", queryPlanHelp, route, version/10000)
	value := path.value
	if value == "" {
		value = "(empty)"
	}
	fmt.Fprintf(&b, "Database: %s. Recorded role: %s. Planning role: %s. search_path: %s. Source: %s. Effective schemas: %s.\n",
		orUnknown(stmt.database), orUnknown(stmt.user), planningRole, value, path.source, schemas)
	b.WriteString("The search path uses current defaults. The statistics view omits application-session overrides. Row-level security and other planner settings follow the planning session.\n")

	// The plan session sets plan_cache_mode and search_path itself; the route and the line above name them.
	var settings []string
	for key, value := range plan.settings {
		if key != "plan_cache_mode" && key != "search_path" {
			settings = append(settings, key+" = "+formatValue(value))
		}
	}
	if len(settings) > 0 {
		slices.Sort(settings)
		fmt.Fprintf(&b, "Planner settings that differ from their defaults: %s.\n", strings.Join(settings, ", "))
	}
	if stmt.check.squashedList {
		b.WriteString("pg_stat_statements merged a list of constants into one placeholder, so this is the plan " +
			"for a one-element list.\n")
	}
	fmt.Fprintf(&b, "\nStatement: %s", strmutil.TruncateText(stmt.text, maxQueryTextLength))
	return b.String()
}
