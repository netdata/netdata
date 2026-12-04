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
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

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

// This query runs under the startup path, before collector setup pins pg_catalog.
const planStartupSQL = `SELECT pg_catalog.current_setting('server_version_num'::pg_catalog.text),
  s.setting, s.source, current_user, d.datname, d.oid, pg_catalog.encode(` + databaseStartupBytesSQL + `, 'hex'::pg_catalog.text)
FROM pg_catalog.pg_settings s
JOIN pg_catalog.pg_database d ON d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
WHERE s.name OPERATOR(pg_catalog.=) 'search_path'::pg_catalog.text`
