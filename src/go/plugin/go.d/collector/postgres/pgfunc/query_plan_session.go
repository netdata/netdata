// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
)

// genericPlan is a statement's estimated generic plan and the session PostgreSQL planned it in.
type genericPlan struct {
	plan    *explain.Plan
	startup targetStartup
	path    searchPathSetting
	schemas string
}

// planSession is a private connection to the statement's database, inside its read-only plan transaction, whose route
// readTargetStartup verified and whose search path holds only the system catalog schemas.
type planSession struct {
	conn    PlanConn
	timeout functionTimeout
	startup targetStartup
}

// planGeneric plans the statement on a private connection to its database, inside a read-only transaction. It
// returns the plan, or the response that reports why there is none. The statement's database label and role name
// follow the planning connection.
func (r *Router) planGeneric(
	ctx context.Context,
	timeout functionTimeout,
	stmt *viewStatement,
	sharedMetricsConn bool,
) (*genericPlan, *funcapi.FunctionResponse) {
	checkAdmission := func() *funcapi.FunctionResponse {
		if resp := timeout.interruption(ctx, nil); resp != nil {
			return resp
		}
		if sharedMetricsConn || !r.deps.PlanConnAllowed() {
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
	startup, resp := readTargetStartup(ctx, conn, timeout, stmt)
	if resp != nil {
		return nil, resp
	}
	stmt.database = startup.databaseLabel
	if _, err := conn.SimpleQuery(ctx, catalogSearchPathSQL); err != nil {
		return nil, timeout.queryError(ctx, err, "failed to set the plan connection's catalog search path")
	}
	session := &planSession{conn: conn, timeout: timeout, startup: startup}
	roleName, resp := session.authorizeRole(ctx, r.cfg.Functions.QueryPlan.PlanAllStatements, stmt.roleOID)
	if resp != nil {
		return nil, resp
	}
	// The recorded role may have been renamed since listing. Use the name resolved from its OID.
	stmt.roleName = roleName
	path, resp := session.searchPath(ctx, stmt)
	if resp != nil {
		return nil, resp
	}
	schemas, resp := session.configure(ctx, path)
	if resp != nil {
		return nil, resp
	}
	plan, resp := session.readPlan(ctx, stmt.planSQL)
	if resp != nil {
		return nil, resp
	}
	if resp := session.end(ctx); resp != nil {
		return nil, resp
	}
	return &genericPlan{plan: plan, startup: startup, path: path, schemas: schemas}, nil
}

// configure sets the plan transaction's timeouts and the statement's search_path, and returns the schemas the
// statement's names resolve in.
func (s *planSession) configure(ctx context.Context, path searchPathSetting) (string, *funcapi.FunctionResponse) {
	budget := s.timeout.duration.Milliseconds()
	_, err := s.conn.Query(ctx, planTransactionSettingsSQL,
		strconv.FormatInt(max(budget, 1), 10), strconv.FormatInt(max(budget/2, 1), 10), path.value)
	if err != nil {
		return "", s.timeout.queryError(ctx, err, "failed to configure the plan session")
	}

	schemas, err := s.conn.QueryRow(ctx, effectiveSchemasSQL)
	if err != nil {
		return "", s.timeout.queryError(ctx, err, "failed to read the plan session's effective schemas")
	}
	if len(schemas) != 1 || schemas[0] == "" {
		return "", funcapi.InternalErrorResponse("could not determine the plan session's effective schemas")
	}
	return schemas[0], nil
}

type targetStartup struct {
	version       int
	searchPath    searchPathSetting
	planningRole  string
	databaseLabel string
}

// readTargetStartup verifies the database route and captures the original search_path before session setup.
func readTargetStartup(
	ctx context.Context, conn PlanConn, timeout functionTimeout, stmt *viewStatement,
) (targetStartup, *funcapi.FunctionResponse) {
	if _, err := conn.SimpleQuery(ctx, utf8ClientEncodingSQL); err != nil {
		return targetStartup{}, timeout.queryError(ctx, err, "setting the planning connection's client encoding")
	}
	row, err := conn.QueryRow(ctx, planStartupSQL)
	if err != nil {
		return targetStartup{}, timeout.verificationError(ctx, err,
			"failed to verify the planning connection for database %q (OID %d)", stmt.database, stmt.databaseOID)
	}
	// The path may be empty, and the version has its own diagnostic.
	if len(row) != 7 || slices.Contains(row[2:], "") {
		return targetStartup{}, funcapi.ErrorResponse(503,
			"incomplete startup information on the planning connection for database %q (OID %d)",
			stmt.database, stmt.databaseOID)
	}
	targetName, targetOID, nameHex := row[4], row[5], row[6]
	if targetOID != strconv.FormatUint(uint64(stmt.databaseOID), 10) {
		return targetStartup{}, funcapi.ErrorResponse(503,
			"expected database %q (OID %d) but the planning connection reached %q (OID %s)",
			stmt.database, stmt.databaseOID, targetName, targetOID)
	}
	version, err := strconv.Atoi(row[0])
	if err != nil {
		return targetStartup{}, funcapi.InternalErrorResponse("invalid plan server version %q", row[0])
	}
	if resp := unsupportedPlanVersion(version); resp != nil {
		return targetStartup{}, resp
	}
	// The same catalog name can render differently in two database encodings. Keep its listing
	// label unless the name changed or only the target can supply a UTF8 label.
	databaseLabel := stmt.database
	if nameHex != hex.EncodeToString([]byte(stmt.startupName)) || !utf8.ValidString(databaseLabel) {
		databaseLabel = targetName
	}
	startup := targetStartup{
		version:       version,
		searchPath:    searchPathSetting{value: row[1], source: row[2]},
		planningRole:  row[3],
		databaseLabel: databaseLabel,
	}
	return startup, nil
}

// An unverifiable target is unavailable. Preserve the shared cancellation and timeout responses.
func (t functionTimeout) verificationError(ctx context.Context, err error, format string, args ...any) *funcapi.FunctionResponse {
	resp := t.queryError(ctx, err, format, args...)
	if resp.Status == 500 {
		resp.Status = 503
	}
	return resp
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

// SQLSTATE codes a plan request maps to its own statuses.
const (
	sqlStateTooManyConnections           = "53300"
	sqlStateLockNotAvailable             = "55P03"
	sqlStateUnknownDatabase              = "3D000"
	sqlStateInsufficientPrivilege        = "42501"
	sqlStateInvalidSchemaName            = "3F000"
	sqlStateWrongObjectType              = "42809"
	sqlStateCharacterNotInRepertoire     = "22021"
	sqlStateUntranslatableCharacter      = "22P05"
	sqlStateObjectNotInPrerequisiteState = "55000"
	sqlStateSyntaxError                  = "42601"
	sqlStateIndeterminateDatatype        = "42P18"
)

// readPlan asks PostgreSQL for one generic plan and checks it before any rows are rendered.
// GENERIC_PLAN needs the simple protocol, which can run multiple statements. First use the extended
// protocol to require a single statement: parse PREPARE on PostgreSQL 16+, or run PREPARE on 12–15.
func (s *planSession) readPlan(ctx context.Context, statementSQL string) (*explain.Plan, *funcapi.FunctionResponse) {
	prepare := "PREPARE " + preparedPlanName + " AS " + statementSQL
	var out []string
	var err error
	if s.startup.version >= pgVersion16 {
		if err := s.conn.Parse(ctx, prepare); err != nil {
			return nil, planError(ctx, s.timeout, err, "failed to parse the statement")
		}
		out, err = s.conn.SimpleQuery(ctx, "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) "+statementSQL)
	} else {
		out, err = explainPrepared(ctx, s.conn, prepare)
	}
	if err != nil {
		return nil, planError(ctx, s.timeout, err, "failed to plan the statement")
	}
	if len(out) != 1 {
		return nil, funcapi.InternalErrorResponse("EXPLAIN returned %d rows, want 1", len(out))
	}
	plan, err := explain.ParseJSON([]byte(out[0]))
	if err != nil {
		return nil, funcapi.InternalErrorResponse("%v", err)
	}
	if reason := planRefusal(plan.Inspect(), s.startup.version); reason != "" {
		return nil, notExplainedResponse(reason)
	}
	return plan, nil
}

// end ends the plan transaction.
func (s *planSession) end(ctx context.Context) *funcapi.FunctionResponse {
	// A transaction pooler can release the backend as soon as ROLLBACK succeeds.
	// Remove the named SQL statement while still pinned. Native EXPLAIN uses an unnamed protocol statement.
	if s.startup.version < pgVersion16 {
		if _, err := s.conn.SimpleQuery(ctx, "DEALLOCATE "+preparedPlanName); err != nil {
			return s.timeout.queryError(ctx, err, "deallocating the plan statement")
		}
	}
	if _, err := s.conn.SimpleQuery(ctx, "ROLLBACK"); err != nil {
		return s.timeout.queryError(ctx, err, "ending the plan transaction")
	}
	return nil
}

const preparedPlanName = "netdata_query_plan"

// planTransactionSettingsSQL configures the plan transaction: the statement and lock timeouts in milliseconds, the
// statement's search_path, the string syntax the statement check assumes, and generic plans for prepared statements.
const planTransactionSettingsSQL = `SELECT pg_catalog.set_config('statement_timeout', $1, true), pg_catalog.set_config('lock_timeout', $2, true), ` +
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
	if resp := placeholderPlanError(pgErr); resp != nil {
		return resp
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

// placeholderRef matches a placeholder PostgreSQL names in an error, such as $1.
var placeholderRef = regexp.MustCompile(`\$[0-9]+`)

// placeholderPlanError explains a planning error at a placeholder in the recorded text, or returns nil for other
// errors. A syntax error at a placeholder means the statistics view recorded it in place of a constant, since the
// executions' own text parsed. A type error does not tell its origin: the view also records an application's own
// parameters, without the types the application sent.
func placeholderPlanError(pgErr *pgconn.PgError) *funcapi.FunctionResponse {
	placeholder := placeholderRef.FindString(pgErr.Message)
	if placeholder == "" {
		return nil
	}
	const prefix = "PostgreSQL cannot plan the statement from its recorded text: "
	switch pgErr.Code {
	case sqlStateSyntaxError:
		return funcapi.ErrorResponse(400, prefix+"the statistics view recorded %s in place of a constant, and "+
			"PostgreSQL accepts no placeholder there, as in interval '7 days' (%s)", placeholder, pgErr.Message)
	case sqlStateIndeterminateDatatype:
		return funcapi.ErrorResponse(400, prefix+"PostgreSQL cannot tell the type of %s from the recorded text, which "+
			"keeps neither the values nor the parameter types of the executions (%s)", placeholder, pgErr.Message)
	}
	return nil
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
