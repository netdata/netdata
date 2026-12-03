// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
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
		ID:         paramStatement,
		Name:       "Statement",
		Help:       "Statements of the query statistics view by total execution time; only read statements are explained",
		Selection:  funcapi.ParamSelect,
		Options:    options,
		UniqueView: true,
	}
}

// Reasons a listed statement is not explained, besides those of checkStatement. They are shown to the operator.
const (
	reasonHiddenText    = "the monitoring user cannot see its text (grant it pg_read_all_stats)"
	reasonTruncated     = "pg_stat_monitor shortened its text (pg_stat_monitor.pgsm_query_max_len)"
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
	database    string // "" when the database was dropped
	user        string // "" when the role was dropped
	roleOID     uint32 // effective role recorded by the provider, zero when unavailable
	previewOnly bool   // the selector has only a prefix and must fetch the selected row again
	assumable   bool   // its role can act as the monitoring role, so the default mode explains it without widening
	check       statementCheck
	reason      string // why it is not explained, "" when it is
}

// statementSource reads the verified view using the transaction that holds its lock.
type statementSource struct {
	tx   *sql.Tx
	src  statsViewIdentity
	view map[string]bool
	cols []pgColumn
	// maxTextLen is pg_stat_monitor's text limit in bytes, 0 for pg_stat_statements, which keeps the whole text.
	maxTextLen int
	// planAll is functions.query_plan.plan_all_statements. roleSafe is whether the monitoring role is safe to widen
	// planning to, read once when planAll is on; it is unused when planAll is off.
	planAll  bool
	roleSafe bool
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
// statement, or of the first explainable one when none is selected.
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

	timeout := f.router.cfg.queryPlanTimeout()
	ctx, cancel := context.WithTimeout(ctx, timeout.value)
	defer cancel()

	target, resp := f.findTarget(ctx, timeout, req.Info, requested)
	switch {
	case target == nil:
		return resp
	case req.Info:
		return &funcapi.FunctionResponse{
			Status:         200,
			Help:           queryPlanHelp,
			RequiredParams: target.selector,
		}
	case resp == nil:
		resp = f.explain(ctx, timeout, target.stmt)
	}
	if resp.Status < 400 {
		resp.RequiredParams = target.selector
	}
	return resp
}

// planTarget is what a request reads from the statistics view: the selector and the statement to plan.
type planTarget struct {
	selector []funcapi.ParamConfig
	stmt     *planStatement
}

// findTarget reads the server version, the statement selector and, for a data request, the requested statement. It
// releases its connection before returning, so a plan request holds one connection at a time. A connection from
// Deps.Conn also leaves a metrics session open when it shares the metrics pool, so the plan session opened next is
// always a second session and never takes the only one a server allows. A nil target comes with the response that
// reports why there is none; a target with a response has a selector but no statement.
func (f *funcQueryPlan) findTarget(
	ctx context.Context,
	timeout functionTimeout,
	info bool,
	requested string,
) (*planTarget, *funcapi.FunctionResponse) {
	read, resp := f.router.beginStatsRead(ctx, timeout)
	if resp != nil {
		return nil, resp
	}
	defer read.close()

	version, err := readServerVersion(ctx, read.tx)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "failed to query the server version")
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return nil, resp
	}

	source, resp := f.statementSource(ctx, read.tx, timeout)
	if resp != nil {
		return nil, resp
	}
	listed, err := source.top(ctx, f.router.cfg.topQueriesLimit())
	if err != nil {
		return nil, source.readError(ctx, timeout, err, "failed to list statements")
	}
	target := &planTarget{
		selector: []funcapi.ParamConfig{statementParam(statementOptions(listed))},
	}
	if info {
		return target, nil
	}
	target.stmt, resp = f.selectStatement(ctx, timeout, source, listed, requested)
	return target, resp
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
	cols := make([]pgColumn, 0, len(statementColumns)+1)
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

	// The provider key also feeds the public Row ID, where older pg_stat_monitor uses regrole's text.
	// Keep its numeric form separate for role checks.
	cols = append(cols, pgColumn{
		ColumnMeta: funcapi.ColumnMeta{Name: "roleOID"},
		agg:        aggKey,
		src:        "userid",
		format:     "%s::pg_catalog.oid",
	})
	source := &statementSource{
		tx:      tx,
		src:     locked,
		view:    view,
		cols:    cols,
		planAll: f.router.cfg.Functions.QueryPlan.PlanAllStatements,
	}
	if source.planAll {
		// Decide once whether the monitoring role is safe to widen planning to; the plan connection re-checks it
		// before any EXPLAIN. When it is unsafe, plan_all_statements falls back to the per-statement default mode.
		unsafeRole, err := roleUnsafeToPlan(ctx, tx)
		if err != nil {
			return nil, timeout.queryError(ctx, err, "failed to check the monitoring role's privileges")
		}
		source.roleSafe = unsafeRole == ""
	}
	if src.name == queryStatsSourcePgStatMonitor {
		limit, err := pgsmTextLimit(ctx, tx)
		if err != nil {
			return nil, timeout.queryError(ctx, err, "failed to read pg_stat_monitor.pgsm_query_max_len")
		}
		source.maxTextLen = limit
	}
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
	return s.query(ctx, buildTopQueriesSQL(s.src.queryStatsSource, s.view, s.cols, "totalTime", limit), true)
}

// byID returns the statement with the given top-queries Row ID, or nil when the view no longer has it.
func (s *statementSource) byID(ctx context.Context, id string) (*planStatement, error) {
	inner := `SELECT * FROM (` + statementsSQL(s.src.queryStatsSource, s.view, s.cols) + `) s WHERE s."rowId" = $3`
	found, err := s.query(ctx, inner, false, id)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

var errStatsViewChanged = errors.New("statistics view membership or access changed")

func (s *statementSource) readError(ctx context.Context, timeout functionTimeout, err error, operation string) *funcapi.FunctionResponse {
	if ctx.Err() == nil {
		qualified := pgx.Identifier{s.src.schema, string(s.src.name)}.Sanitize()
		if errors.Is(err, errStatsViewChanged) {
			return funcapi.ErrorResponse(503, "The statistics view changed during the request. Check extension membership and view-level SELECT on %s, then retry", qualified)
		}
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42501" {
			return funcapi.ErrorResponse(503, "Cannot read %s. Check schema USAGE and view-level SELECT. PostgreSQL reported: %s", qualified, pgErr.Message)
		}
	}
	return timeout.queryError(ctx, err, "%s", operation)
}

// query returns a bounded text preview for a list, or the complete text for a selected Row ID.
// One extra character distinguishes a potentially incomplete prefix. The provider's byte length is
// used independently to detect pg_stat_monitor truncation, including on non-UTF8 servers.
func (s *statementSource) query(ctx context.Context, inner string, listing bool, lookupArgs ...any) ([]planStatement, error) {
	textExpr := `s."query"`
	orderBy := ""
	if listing {
		textExpr = fmt.Sprintf(`pg_catalog.left(s."query", %d)`, maxQueryTextLength+1)
		orderBy = ` ORDER BY s."totalTime" DESC NULLS LAST`
	}
	query := verifiedStatsReadSQL + `SELECT s."rowId", ` + textExpr + `, s."database", s."user", pg_catalog.octet_length(s."query"),
		CASE WHEN s."user" IS NULL THEN false ELSE pg_catalog.pg_has_role(s."roleOID", current_user, 'USAGE') END,
		s."roleOID", verified.ok FROM verified LEFT JOIN (` + inner + `) s ON verified.ok` + orderBy
	args := append([]any{s.src.extensionOID, s.src.viewOID}, lookupArgs...)
	rows, err := s.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var found []planStatement
	for rows.Next() {
		var id, text, database, user sql.NullString
		var verified bool
		var sourceBytes sql.NullInt64
		var assumable sql.NullBool
		var roleOID sql.Null[uint32]
		if err := rows.Scan(&id, &text, &database, &user, &sourceBytes, &assumable, &roleOID, &verified); err != nil {
			return nil, err
		}
		if !verified {
			return nil, errStatsViewChanged
		}
		if !id.Valid { // The verified view has no matching statement.
			continue
		}
		stmt := planStatement{
			id: id.String, text: text.String, database: database.String, user: user.String, roleOID: roleOID.V,
			assumable:   assumable.Valid && assumable.Bool,
			previewOnly: listing && utf8.RuneCountInString(text.String) > maxQueryTextLength,
		}
		if err := s.check(ctx, &stmt, sourceBytes.Int64); err != nil {
			return nil, err
		}
		found = append(found, stmt)
	}
	return found, rows.Err()
}

func (s *statementSource) check(ctx context.Context, stmt *planStatement, sourceBytes int64) error {
	var err error
	switch {
	case stmt.text == insufficientPrivilegeText:
		stmt.reason = reasonHiddenText
		return nil
	case s.maxTextLen > 0 && sourceBytes > int64(s.maxTextLen-utf8.UTFMax):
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
	case stmt.database == "":
		stmt.reason = reasonNoDatabase
	case !stmt.assumable && !(s.planAll && s.roleSafe):
		if s.planAll {
			stmt.reason = reasonPlanAllRole
		} else {
			stmt.reason = reasonRolePrivilege
		}
	}
	return nil
}

// statementOptions marks the first candidate as the selector default. Long previews can still be refused on selection.
func statementOptions(stmts []planStatement) []funcapi.ParamOption {
	options := make([]funcapi.ParamOption, 0, len(stmts))
	hasDefault := false
	for _, s := range stmts {
		opt := funcapi.ParamOption{
			ID:       statementOptionID(s.id),
			Name:     statementLabel(s),
			Disabled: s.reason != "",
		}
		if !opt.Disabled && !hasDefault {
			opt.Default, hasDefault = true, true
		}
		options = append(options, opt)
	}
	return options
}

// statementOptionID encodes a top-queries Row ID as a selector option ID. Row IDs hold spaces, and the Agent splits
// the arguments of a function call on spaces.
func statementOptionID(rowID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(rowID))
}

// requestedRowID returns the Row ID a request names: an option ID, or a top-queries Row ID as is.
func requestedRowID(requested string) (string, bool) {
	if strings.HasPrefix(requested, "[") {
		return requested, true
	}
	rowID, err := base64.RawURLEncoding.DecodeString(requested)
	return string(rowID), err == nil
}

// statementLabel reads "database · user · statement", with the statement on one line and shortened. A statement
// Netdata does not explain shows its command keyword and the reason instead.
func statementLabel(s planStatement) string {
	if s.reason != "" {
		// Only the command keyword: pg_stat_statements keeps the literals of utility statements, such as
		// CREATE ROLE ... PASSWORD, and the reason is all the operator can act on.
		command := s.check.command
		if command == "" || s.reason == reasonHiddenText {
			command = "statement"
		}
		return fmt.Sprintf("%s · %s · %s (not explained: %s)", orUnknown(s.database), orUnknown(s.user), command,
			s.reason)
	}
	if s.previewOnly {
		command := s.check.command
		if command == "" {
			command = "statement"
		}
		return fmt.Sprintf("%s · %s · %s · %s (full text checked on selection)", orUnknown(s.database), orUnknown(s.user), command, s.id)
	}
	text := strmutil.TruncateText(strings.Join(strings.Fields(s.text), " "), maxLabelLength)
	return fmt.Sprintf("%s · %s · %s", orUnknown(s.database), orUnknown(s.user), text)
}

func orUnknown(name string) string {
	if name == "" {
		return "unknown"
	}
	return name
}

// selectStatement finds the requested statement in the listed ones or, failing that, in the whole view.
func (f *funcQueryPlan) selectStatement(
	ctx context.Context,
	timeout functionTimeout,
	source *statementSource,
	listed []planStatement,
	requested string,
) (*planStatement, *funcapi.FunctionResponse) {
	var rowID string
	if requested != "" {
		var ok bool
		if rowID, ok = requestedRowID(requested); !ok {
			return nil, funcapi.ErrorResponse(400, "invalid %s: not a statement ID", paramStatement)
		}
	}
	for i := range listed {
		stmt := &listed[i]
		if requested != "" && stmt.id != rowID {
			continue
		}
		if stmt.previewOnly && stmt.reason == "" {
			full, err := source.byID(ctx, stmt.id)
			if err != nil {
				return nil, source.readError(ctx, timeout, err, "failed to look up the statement")
			}
			stmt = full
		}
		if requested != "" {
			return selectedStatement(stmt, source.src.name)
		}
		if stmt != nil && stmt.reason == "" {
			return stmt, nil
		}
	}
	if requested == "" {
		return nil, funcapi.ErrorResponse(404, "%s lists no statement Netdata explains", source.src.name)
	}
	stmt, err := source.byID(ctx, rowID)
	if err != nil {
		return nil, source.readError(ctx, timeout, err, "failed to look up the statement")
	}
	return selectedStatement(stmt, source.src.name)
}

func selectedStatement(stmt *planStatement, provider queryStatsSourceName) (*planStatement, *funcapi.FunctionResponse) {
	if stmt == nil {
		return nil, funcapi.ErrorResponse(404,
			"the statement is no longer in %s. Request info again to refresh the statement choices.", provider)
	}
	if stmt.reason != "" {
		return nil, funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", stmt.reason)
	}
	return stmt, nil
}

// planRoleGuardSQL returns the monitoring role name when it is unsafe to plan as, or the empty string when it is safe.
// Unsafe means the role is a superuser, or a member (direct or indirect, including NOINHERIT grants reached with SET
// ROLE) of a superuser role or of a role that can run server programs or read or write server files. EXPLAIN runs the
// statement's IMMUTABLE and STABLE functions as this role while planning, so such a role turns planning into a
// privilege escalation. Membership is tested with MEMBER, not USAGE, because a NOINHERIT member can still SET ROLE. It
// runs as the monitoring role, so current_user is it. The named predefined roles exist on PostgreSQL 11+, and this
// Function needs 12+, so they are always present.
const planRoleGuardSQL = `
SELECT CASE WHEN
  (SELECT r.rolsuper FROM pg_catalog.pg_roles r WHERE r.rolname = current_user)
  OR EXISTS (
    SELECT 1 FROM pg_catalog.pg_roles r
    WHERE (r.rolsuper
        OR r.rolname IN ('pg_execute_server_program', 'pg_write_server_files', 'pg_read_server_files'))
      AND pg_catalog.pg_has_role(current_user, r.oid, 'MEMBER')
  )
THEN current_user::text ELSE '' END`

// refusePlanRole refuses to plan when the monitoring role could escalate privileges while planning, checked on the
// connection that would plan. A nil response means the role is safe. It fails closed: any error or unexpected result
// returns a response, so the caller never reaches EXPLAIN.
func refusePlanRole(ctx context.Context, timeout functionTimeout, conn PlanConn) *funcapi.FunctionResponse {
	out, err := conn.Query(ctx, planRoleGuardSQL)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to check the monitoring role's privileges")
	}
	if len(out) != 1 {
		return funcapi.InternalErrorResponse("role-privilege check returned %d rows, want 1", len(out))
	}
	role := out[0]
	if role == "" {
		return nil
	}
	// 503, not 403: the Agent reserves 403 for caller access control, and this is a deployment-configuration
	// condition, like the other unavailable states of this Function.
	return funcapi.ErrorResponse(503,
		"refusing to plan: the monitoring role %q is a superuser or can run server programs or read or write server "+
			"files, so planning a statement could run its functions with those privileges. Use a dedicated "+
			"non-superuser role for query plans; see the collector's setup documentation.", role)
}

// roleUnsafeToPlan returns the monitoring role name when it is unsafe to widen planning to statements of any role, or
// the empty string when it is safe. It runs on the listing connection, so plan_all_statements can show which
// statements it widens to; the plan connection re-checks the role before any EXPLAIN. See planRoleGuardSQL.
func roleUnsafeToPlan(ctx context.Context, db Queryer) (string, error) {
	var role sql.NullString
	if err := db.QueryRowContext(ctx, planRoleGuardSQL).Scan(&role); err != nil {
		return "", err
	}
	return role.String, nil
}

// explain plans the statement on a connection to its database, in a read-only transaction that ends with the
// connection.
//
// The simple query protocol runs every statement of a text, and GENERIC_PLAN needs it. So the server checks that
// the text is one statement first: PostgreSQL 16+ parse PREPARE of it without running it, and 12-15 run PREPARE,
// both over the extended protocol, which rejects a text holding several statements.
func (f *funcQueryPlan) explain(
	ctx context.Context,
	timeout functionTimeout,
	stmt *planStatement,
) *funcapi.FunctionResponse {
	conn, err := f.router.deps.ConnectDatabase(ctx, stmt.database)
	if err != nil {
		if connectionLimitReached(err) {
			// Plans never share the metrics connection: the plan session changes settings and may plan in another
			// database.
			return funcapi.ErrorResponse(503, "the server refused a connection to database %q because of a "+
				"connection limit; a query plan needs one connection besides the metrics connection", stmt.database)
		}
		return timeout.queryError(ctx, err, "failed to connect to database %q", stmt.database)
	}
	defer func() { _ = conn.Close(ctx) }()

	// A statement plan_all_statements widened to (its role cannot act as the monitoring role) is safe only while the
	// monitoring role itself is safe, so confirm it on the connection that will plan, before any EXPLAIN runs its
	// functions. A statement the default mode already allows (assumable) needs no such check: its role already has the
	// monitoring role's privileges.
	if !stmt.assumable {
		if resp := refusePlanRole(ctx, timeout, conn); resp != nil {
			return resp
		}
	}

	if _, err := conn.SimpleQuery(ctx, "BEGIN READ ONLY"); err != nil {
		return timeout.queryError(ctx, err, "failed to start a read-only transaction")
	}
	versionRows, err := conn.Query(ctx, serverVersionSQL)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to query the plan server version")
	}
	if len(versionRows) != 1 {
		return funcapi.InternalErrorResponse("server version query returned %d rows, want 1", len(versionRows))
	}
	version, err := strconv.Atoi(versionRows[0])
	if err != nil {
		return funcapi.InternalErrorResponse("invalid plan server version %q", versionRows[0])
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return resp
	}
	searchPath, err := statementSearchPath(ctx, conn, stmt)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to read the search_path of role %q", stmt.user)
	}
	budget := timeout.value.Milliseconds()
	_, err = conn.Query(ctx, planSessionSQL,
		strconv.FormatInt(max(budget, 1), 10), strconv.FormatInt(max(budget/2, 1), 10), searchPath)
	if err != nil {
		return timeout.queryError(ctx, err, "failed to configure the plan session")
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
	if plan.root.containsNodeType("ModifyTable") {
		return funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", reasonModifiesData)
	}

	if plan.root.containsNodeType("LockRows") {
		return funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", reasonLocksRows)
	}

	cs := planColumnSet()
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              planHelp(version, stmt, searchPath, plan),
		Columns:           cs.BuildColumns(),
		Data:              planData(planRows(plan.root)),
		DefaultSortColumn: "rowId",
	}
}

// planSessionSQL configures the plan transaction: the statement and lock timeouts in milliseconds, the statement's
// search_path, the string syntax the statement check assumes, and generic plans for prepared statements.
const planSessionSQL = `SELECT set_config('statement_timeout', $1, true), set_config('lock_timeout', $2, true), ` +
	`set_config('standard_conforming_strings', 'on', true), set_config('search_path', $3, true), ` +
	`set_config('plan_cache_mode', 'force_generic_plan', true)`

const preparedParamsSQL = "SELECT cardinality(parameter_types) FROM pg_catalog.pg_prepared_statements WHERE name = $1"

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

// searchPathSQL returns the search_path the statement's role gets in its database (ALTER ROLE ... IN DATABASE,
// then ALTER ROLE, ALTER DATABASE and ALTER ROLE ALL, the order PostgreSQL applies them in), else the plan
// session's own.
const searchPathSQL = `
SELECT COALESCE((
  SELECT substr(c, strpos(c, '=') + 1)
  FROM pg_catalog.pg_db_role_setting s, unnest(s.setconfig) AS c
  WHERE split_part(c, '=', 1) = 'search_path'
    AND s.setrole IN (0, (SELECT oid FROM pg_catalog.pg_roles WHERE rolname = $1))
    AND s.setdatabase IN (0, (SELECT oid FROM pg_catalog.pg_database WHERE datname = $2))
  ORDER BY (s.setrole <> 0) DESC, (s.setdatabase <> 0) DESC
  LIMIT 1
), current_setting('search_path'))`

func statementSearchPath(ctx context.Context, conn PlanConn, stmt *planStatement) (string, error) {
	out, err := conn.Query(ctx, searchPathSQL, stmt.user, stmt.database)
	if err != nil {
		return "", err
	}
	if len(out) != 1 {
		return "", fmt.Errorf("search_path query returned %d rows, want 1", len(out))
	}
	return replaceUserInSearchPath(out[0], stmt.user), nil
}

// replaceUserInSearchPath names the statement role where the path says "$user", which would otherwise resolve to
// the monitoring role.
func replaceUserInSearchPath(path, role string) string {
	var elems []string
	var cur strings.Builder
	quoted := false
	for i := 0; i < len(path); i++ {
		c := path[i]
		switch {
		case c == '"':
			quoted = !quoted
			cur.WriteByte(c)
		case c == ',' && !quoted:
			elems = append(elems, cur.String())
			cur.Reset()
		default:
			cur.WriteByte(c)
		}
	}
	elems = append(elems, cur.String())

	kept := elems[:0]
	for _, e := range elems {
		e = strings.TrimSpace(e)
		if isSearchPathUser(e) {
			if role == "" {
				// The role was dropped; PostgreSQL skips "$user" when no schema matches.
				continue
			}
			e = pgx.Identifier{role}.Sanitize()
		}
		kept = append(kept, e)
	}
	return strings.Join(kept, ", ")
}

// isSearchPathUser reports whether a search_path element is the special "$user" marker. PostgreSQL downcases an
// unquoted element before matching, so $USER is the marker too; a quoted "$user" keeps its case and "$USER" is a
// plain schema name.
func isSearchPathUser(e string) bool {
	if len(e) >= 2 && e[0] == '"' && e[len(e)-1] == '"' {
		return e == `"$user"`
	}
	return strings.EqualFold(e, "$user")
}

// Legacy EXPLAIN EXECUTE can fail a domain constraint when it supplies NULL for a parameter.
var errLegacyPlanConstraint = errors.New("PostgreSQL reported a domain constraint while planning with NULL parameter values")

// SQLSTATE codes a plan request maps to its own statuses.
const (
	sqlStateTooManyConnections = "53300"
	sqlStateLockNotAvailable   = "55P03"
	sqlStateQueryCanceled      = "57014"
	sqlStateUnknownDatabase    = "3D000"
)

// planError maps a failed PREPARE or EXPLAIN of the statement: statement and privilege errors are the statement's
// (400), a lock wait past lock_timeout is a busy table (503), statement_timeout is a timeout (504); the rest follows
// queryError.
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
	case pgErr.Code == sqlStateQueryCanceled:
		return timeout.timedOut()
	case strings.HasPrefix(pgErr.Code, "42"), pgErr.Code == sqlStateUnknownDatabase:
		return funcapi.ErrorResponse(400, "PostgreSQL cannot plan the statement from its text: %s", pgErr.Message)
	}
	return timeout.queryError(ctx, err, format, args...)
}

// connectionLimitReached reports a connection refused because the role, the database or the server reached its
// connection limit.
func connectionLimitReached(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == sqlStateTooManyConnections
}

// planHelp describes the plan: what it is, the statement, and what it was planned with.
func planHelp(version int, stmt *planStatement, searchPath string, plan *explainPlan) string {
	route := "EXPLAIN (GENERIC_PLAN)"
	if version < pgVersion16 {
		route = "PREPARE with plan_cache_mode = force_generic_plan"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s Planned with %s on PostgreSQL %d.\n\n", queryPlanHelp, route, version/10000)
	fmt.Fprintf(
		&b,
		"Database: %s. User: %s. search_path: %s.\n",
		orUnknown(stmt.database),
		orUnknown(stmt.user),
		searchPath,
	)

	// The plan session sets plan_cache_mode and search_path itself; the route and the line above name them.
	var settings []string
	for _, s := range plan.settings {
		if s.key != "plan_cache_mode" && s.key != "search_path" {
			settings = append(settings, s.key+" = "+formatValue(s.value))
		}
	}
	if len(settings) > 0 {
		fmt.Fprintf(&b, "Planner settings that differ from their defaults: %s.\n", strings.Join(settings, ", "))
	}
	if stmt.check.squashedList {
		b.WriteString("pg_stat_statements merged a list of constants into one placeholder, so this is the plan " +
			"for a one-element list.\n")
	}
	fmt.Fprintf(&b, "\nStatement: %s", strmutil.TruncateText(stmt.text, maxQueryTextLength))
	return b.String()
}
