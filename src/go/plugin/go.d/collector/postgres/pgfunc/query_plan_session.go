// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

// explain shows the statement's estimated generic plan.
func (f *funcQueryPlan) explain(
	ctx context.Context,
	timeout functionTimeout,
	selection *planSelection,
) *funcapi.FunctionResponse {
	stmt := selection.statement
	generic, resp := f.router.planGeneric(ctx, timeout, stmt, selection.usedMetricsConnection)
	if resp != nil {
		return resp
	}
	cs := planColumnSet()
	return &funcapi.FunctionResponse{
		Status:            200,
		Help:              planHelp(generic.version, stmt, generic.planningRole, generic.path, generic.schemas, generic.plan),
		Columns:           cs.BuildColumns(),
		Data:              planData(generic.plan.Rows()),
		DefaultSortColumn: "rowId",
	}
}

// genericPlan is a statement's estimated generic plan and the session PostgreSQL planned it in.
type genericPlan struct {
	plan         *explain.Plan
	version      int
	planningRole string
	path         planSearchPath
	schemas      string
}

// planGeneric plans the statement on a private connection to its database, inside a read-only transaction. It
// returns the plan, or the response that reports why there is none. The statement's database label and role name
// follow the planning connection.
func (r *Router) planGeneric(
	ctx context.Context,
	timeout functionTimeout,
	stmt *planStatement,
	usedMetricsConnection bool,
) (*genericPlan, *funcapi.FunctionResponse) {
	checkAdmission := func() *funcapi.FunctionResponse {
		if resp := timeout.interruption(ctx, nil); resp != nil {
			return resp
		}
		if usedMetricsConnection || !r.deps.PlanConnAllowed() {
			return funcapi.ErrorResponse(503, "Query Plan is reserving the connection for metrics collection. Retry when a separate connection is available.")
		}
		return nil
	}
	if resp := checkAdmission(); resp != nil {
		return nil, resp
	}
	conn, err := r.deps.ConnectDatabase(ctx, stmt.startupName)
	if err != nil {
		return nil, timeout.targetAcquisitionError(ctx, err, stmt.database, "failed to connect to database")
	}
	defer func() { _ = conn.Close(ctx) }()

	// Authorization needs a fresh role-catalog snapshot after reading the connection settings.
	if _, err := conn.SimpleQuery(ctx, "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"); err != nil {
		return nil, timeout.targetAcquisitionError(ctx, err, stmt.database, "failed to start a read-only transaction on database")
	}
	// A transaction pooler may have waited for a backend while metrics started sharing.
	if resp := checkAdmission(); resp != nil {
		return nil, resp
	}
	startup, resp := readPlanStartup(ctx, conn, timeout, stmt)
	if resp != nil {
		return nil, resp
	}
	stmt.database = startup.databaseLabel
	if _, err := conn.SimpleQuery(ctx, catalogSearchPathSQL); err != nil {
		return nil, timeout.queryError(ctx, err, "failed to set the plan connection's catalog search path")
	}
	roleName, resp := authorizePlanRole(
		ctx, conn, timeout, startup.version, r.cfg.Functions.QueryPlan.PlanAllStatements, stmt.roleOID)
	if resp != nil {
		return nil, resp
	}
	// The recorded role may have been renamed since listing. Use the name resolved from its OID.
	stmt.roleName = roleName
	path, resp := statementSearchPath(ctx, conn, timeout, stmt, startup.version, startup.searchPath, startup.planningRole)
	if resp != nil {
		return nil, resp
	}
	budget := timeout.value.Milliseconds()
	_, err = conn.Query(ctx, planSessionSQL,
		strconv.FormatInt(max(budget, 1), 10), strconv.FormatInt(max(budget/2, 1), 10), path.value)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "failed to configure the plan session")
	}

	schemas, err := conn.QueryRow(ctx, effectiveSchemasSQL)
	if err != nil {
		return nil, timeout.queryError(ctx, err, "failed to read the plan session's effective schemas")
	}
	if len(schemas) != 1 || schemas[0] == "" {
		return nil, funcapi.InternalErrorResponse("could not determine the plan session's effective schemas")
	}

	plan, resp := readExplainPlan(ctx, conn, timeout, startup.version, stmt.planSQL)
	if resp != nil {
		return nil, resp
	}
	if resp := releasePlanTransaction(ctx, conn, timeout, startup.version); resp != nil {
		return nil, resp
	}
	generic := &genericPlan{
		plan:         plan,
		version:      startup.version,
		planningRole: startup.planningRole,
		path:         path,
		schemas:      schemas[0],
	}
	return generic, nil
}

type planSessionStartup struct {
	version       int
	searchPath    planSearchPath
	planningRole  string
	databaseLabel string
}

// readPlanStartup verifies the database route and captures the original search_path before session setup.
func readPlanStartup(
	ctx context.Context, conn PlanConn, timeout functionTimeout, stmt *planStatement,
) (planSessionStartup, *funcapi.FunctionResponse) {
	if _, err := conn.SimpleQuery(ctx, planClientEncodingSQL); err != nil {
		return planSessionStartup{}, timeout.queryError(ctx, err, "setting the planning connection's client encoding")
	}
	row, err := conn.QueryRow(ctx, planStartupSQL)
	if err != nil {
		return planSessionStartup{}, timeout.verificationError(ctx, err,
			"failed to verify the planning connection for database %q (OID %d)", stmt.database, stmt.databaseOID)
	}
	// The path may be empty, and the version has its own diagnostic.
	if len(row) != 7 || slices.Contains(row[2:], "") {
		return planSessionStartup{}, funcapi.ErrorResponse(503,
			"incomplete startup information on the planning connection for database %q (OID %d)",
			stmt.database, stmt.databaseOID)
	}
	targetName, targetOID, nameHex := row[4], row[5], row[6]
	if targetOID != strconv.FormatUint(uint64(stmt.databaseOID), 10) {
		return planSessionStartup{}, funcapi.ErrorResponse(503,
			"expected database %q (OID %d) but the planning connection reached %q (OID %s)",
			stmt.database, stmt.databaseOID, targetName, targetOID)
	}
	version, err := strconv.Atoi(row[0])
	if err != nil {
		return planSessionStartup{}, funcapi.InternalErrorResponse("invalid plan server version %q", row[0])
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return planSessionStartup{}, resp
	}
	// The same catalog name can render differently in two database encodings. Keep its listing
	// label unless the name changed or only the target can supply a UTF8 label.
	databaseLabel := stmt.database
	if nameHex != hex.EncodeToString([]byte(stmt.startupName)) || !utf8.ValidString(databaseLabel) {
		databaseLabel = targetName
	}
	startup := planSessionStartup{
		version:       version,
		searchPath:    planSearchPath{value: row[1], source: row[2]},
		planningRole:  row[3],
		databaseLabel: databaseLabel,
	}
	return startup, nil
}

// readExplainPlan asks PostgreSQL for one generic plan and checks it before any rows are rendered.
// GENERIC_PLAN needs the simple protocol, which can run multiple statements. First use the extended
// protocol to require a single statement: parse PREPARE on PostgreSQL 16+, or run PREPARE on 12–15.
func readExplainPlan(
	ctx context.Context, conn PlanConn, timeout functionTimeout, version int, statementSQL string,
) (*explain.Plan, *funcapi.FunctionResponse) {
	prepare := "PREPARE " + preparedPlanName + " AS " + statementSQL
	var out []string
	var err error
	if version >= pgVersion16 {
		if err := conn.Parse(ctx, prepare); err != nil {
			return nil, planError(ctx, timeout, err, "failed to parse the statement")
		}
		out, err = conn.SimpleQuery(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) "+statementSQL)
	} else {
		out, err = explainPrepared(ctx, conn, prepare)
	}
	if err != nil {
		return nil, planError(ctx, timeout, err, "failed to plan the statement")
	}
	if len(out) != 1 {
		return nil, funcapi.InternalErrorResponse("EXPLAIN returned %d rows, want 1", len(out))
	}
	plan, err := explain.ParseJSON([]byte(out[0]))
	if err != nil {
		return nil, funcapi.InternalErrorResponse("%v", err)
	}
	if reason := planRefusal(plan.Inspect(), version); reason != "" {
		return nil, funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", reason)
	}
	return plan, nil
}

// planRefusal returns why a decoded generic plan is not shown, or "" when it may be shown.
func planRefusal(in explain.Inspection, version int) string {
	switch {
	case in.ModifiesData:
		return reasonModifiesData
	case in.LocksRows:
		return reasonLocksRows
	case version < pgVersion16 && in.RemovedSubplans:
		return "PostgreSQL omitted partition scans during initialization, so the complete generic plan is unavailable"
	default:
		return ""
	}
}

func releasePlanTransaction(ctx context.Context, conn PlanConn, timeout functionTimeout, version int) *funcapi.FunctionResponse {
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
	return nil
}

const preparedPlanName = "netdata_query_plan"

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
func planHelp(version int, stmt *planStatement, planningRole string, path planSearchPath, schemas string, plan *explain.Plan) string {
	route := "EXPLAIN (GENERIC_PLAN)"
	if version < pgVersion16 {
		route = "PREPARE with plan_cache_mode = force_generic_plan"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s For placeholders such as $1, PostgreSQL infers the type from the recorded SQL. "+
		"A different type in the original statement can change the comparison operator and whether PostgreSQL uses an index. "+
		"Planned with %s on PostgreSQL %d.\n\n", genericPlanHelp, route, version/10000)
	value := path.value
	if value == "" {
		value = "(empty)"
	}
	fmt.Fprintf(&b, "Database: %s. Recorded role: %s. Planning role: %s. search_path: %s. Source: %s. Effective schemas: %s.\n",
		orUnknown(stmt.database), orUnknown(stmt.roleName), planningRole, value, path.source, schemas)
	b.WriteString("The search path uses current defaults. The statistics view omits application-session overrides. Row-level security and other planner settings follow the planning session.\n")

	// The plan session sets plan_cache_mode and search_path itself; the route and the line above name them.
	var settings []string
	for key, value := range plan.Settings() {
		if key != "plan_cache_mode" && key != "search_path" {
			settings = append(settings, key+" = "+value)
		}
	}
	if len(settings) > 0 {
		slices.Sort(settings)
		fmt.Fprintf(&b, "Planner settings that differ from their defaults: %s.\n", strings.Join(settings, ", "))
	}
	if stmt.squashedList {
		b.WriteString("pg_stat_statements merged a list of constants into one placeholder, so this is the plan " +
			"for a one-element list.\n")
	}
	fmt.Fprintf(&b, "\nStatement: %s", strmutil.TruncateText(stmt.text, maxQueryTextLength))
	return b.String()
}

// StartupMessage uses the catalog bytes of datname, even when the client reads SQL results in UTF8.
// On a UTF8 server namesend already returns those bytes, including shared names created in another encoding.
const databaseStartupBytesSQL = `CASE WHEN pg_catalog.getdatabaseencoding() OPERATOR(pg_catalog.=) 'UTF8'::pg_catalog.name
  THEN pg_catalog.namesend(d.datname)
  ELSE pg_catalog.convert_to(d.datname::pg_catalog.text, pg_catalog.getdatabaseencoding()) END`

// This query runs under the startup path, before collector setup pins pg_catalog.
const planStartupSQL = `SELECT pg_catalog.current_setting('server_version_num'::pg_catalog.text),
  s.setting, s.source, current_user, d.datname, d.oid, pg_catalog.encode(` + databaseStartupBytesSQL + `, 'hex'::pg_catalog.text)
FROM pg_catalog.pg_settings s
JOIN pg_catalog.pg_database d ON d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
WHERE s.name OPERATOR(pg_catalog.=) 'search_path'::pg_catalog.text`
