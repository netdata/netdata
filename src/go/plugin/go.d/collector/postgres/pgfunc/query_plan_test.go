// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// planCall is one request a plan connection received.
type planCall struct {
	kind string // "simple", "query" or "parse"
	sql  string
	args []string
}

// fakePlanConn answers plan requests like a server would, recording each one.
type fakePlanConn struct {
	version   string
	calls     []planCall
	fail      map[string]error // a call whose SQL starts with the key fails with the error
	plan      string           // the EXPLAIN output
	params    string           // the parameter count of the prepared statement
	roleGuard string           // the monitoring role name the privilege guard reports; "" means the role is safe
	closed    bool
}

func (c *fakePlanConn) do(kind, sql string, args []string) ([]string, error) {
	c.calls = append(c.calls, planCall{
		kind: kind,
		sql:  sql,
		args: args,
	})
	for prefix, err := range c.fail {
		if strings.HasPrefix(sql, prefix) {
			return nil, err
		}
	}
	switch {
	case sql == "SHOW server_version_num":
		return []string{c.version}, nil
	case strings.Contains(sql, "pg_has_role"):
		return []string{c.roleGuard}, nil
	case strings.HasPrefix(sql, "EXPLAIN"):
		return []string{c.plan}, nil
	case strings.Contains(sql, "pg_db_role_setting"):
		return []string{`"$user", public`}, nil
	case strings.Contains(sql, "cardinality(parameter_types)"):
		return []string{c.params}, nil
	case strings.HasPrefix(sql, "SELECT set_config"):
		return []string{"1000"}, nil
	}
	return nil, nil
}

func (c *fakePlanConn) SimpleQuery(_ context.Context, sql string) ([]string, error) {
	return c.do("simple", sql, nil)
}

func (c *fakePlanConn) Query(_ context.Context, sql string, args ...string) ([]string, error) {
	return c.do("query", sql, args)
}

func (c *fakePlanConn) Parse(_ context.Context, sql string) error {
	_, err := c.do("parse", sql, nil)
	return err
}

func (c *fakePlanConn) Close(context.Context) error {
	c.closed = true
	return nil
}

func readPlanJSON(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "query_plan", name))
	require.NoError(t, err)
	return string(data)
}

// planTest is a router whose statistics view and plan connections are scripted.
type planTest struct {
	router     *router
	db         *sql.DB
	mock       sqlmock.Sqlmock
	conn       *fakePlanConn
	connectErr error    // the error plan connections fail with
	databases  []string // the databases plan connections were opened to
	poolInUse  []int    // the pool connections in use when each plan connection was opened
}

func newPlanTest(t *testing.T, cfg Config) *planTest {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	pt := &planTest{
		db:   db,
		mock: mock,
		conn: &fakePlanConn{
			version: "170002",
			plan:    readPlanJSON(t, "pg17_generic_join.json"),
			params:  "0",
		},
	}
	deps := testDeps{
		db: db,
		connect: func(_ context.Context, database string) (PlanConn, error) {
			pt.databases = append(pt.databases, database)
			pt.poolInUse = append(pt.poolInUse, db.Stats().InUse)
			if pt.connectErr != nil {
				return nil, pt.connectErr
			}
			return pt.conn, nil
		},
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = time.Second
	}
	pt.router = newRouter(deps, cfg)
	return pt
}

func (pt *planTest) expectVersion(version string) {
	expectSafeReadTransaction(pt.mock)
	pt.mock.ExpectQuery(`SHOW server_version_num`).
		WillReturnRows(sqlmock.NewRows([]string{"server_version_num"}).AddRow(version))
}

const (
	planProviderExtensionOID = 47000
	planProviderViewOID      = 48000
)

const planProviderMembershipPattern = `.*c\.relkind = 'v'.*pg_catalog\.pg_depend d ` +
	`.*d\.objid = c\.oid.*d\.refobjid = p\.oid.*d\.deptype = 'e'`

const planStatementReadVerificationPattern = `^WITH verified AS MATERIALIZED \(.*SELECT EXISTS \(.*` +
	`(?:pg_catalog\.)?has_table_privilege\(c\.oid, 'SELECT'\).* ` +
	preferredStatsProviderPattern + planProviderMembershipPattern +
	`.*p\.oid = \$1 AND p\.view_oid = \$2 AND p\.can_select.*AS ok`

const planStatementDataJoinPattern = `.*verified\.ok(?: AS [a-z_]+)? FROM verified LEFT JOIN \(.*`
const planStatementListPattern = `pg_catalog\.left\(s\."query", 4097\)` + planStatementDataJoinPattern +
	`ORDER BY q\."totalTime" DESC NULLS LAST\s+LIMIT 500`
const planStatementByIDPattern = `SELECT s\."rowId", s\."query"` + planStatementDataJoinPattern +
	`WHERE s\."rowId" = \$3`

func (pt *planTest) expectStatementRead(statementPattern string, args ...driver.Value) *sqlmock.ExpectedQuery {
	query := planStatementReadVerificationPattern + `.*` + statementPattern + `.* ON verified\.ok`
	return pt.mock.ExpectQuery(query).WithArgs(append([]driver.Value{planProviderExtensionOID, planProviderViewOID}, args...)...)
}

func (pt *planTest) expectProvider(src queryStatsSource, extensionOID, viewOID int, selectable bool) {
	rows := sqlmock.NewRows([]string{"extension_oid", "extname", "nspname", "view_oid", "can_select"})
	if src.found() {
		rows.AddRow(extensionOID, string(src.name), src.schema, viewOID, selectable)
	}
	pt.mock.ExpectQuery(preferredStatsProviderPattern + planProviderMembershipPattern).
		WillReturnRows(rows).RowsWillBeClosed()
}

func (pt *planTest) expectProviderLock(src queryStatsSource) {
	lock := `LOCK TABLE "` + src.schema + `"."` + string(src.name) + `" IN ACCESS SHARE MODE`
	pt.mock.ExpectExec("^" + regexp.QuoteMeta(lock) + "$").WillReturnResult(sqlmock.NewResult(0, 0))
}

func (pt *planTest) expectVerifiedProvider(src queryStatsSource, view map[string]bool) {
	pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true)
	pt.expectProviderLock(src)
	pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true)

	rows := sqlmock.NewRows([]string{"attname"})
	for name := range view {
		rows.AddRow(name)
	}
	pt.mock.ExpectQuery(`SELECT attname FROM pg_catalog\.pg_attribute WHERE attrelid = \$1`).
		WithArgs(planProviderViewOID).WillReturnRows(rows).RowsWillBeClosed()
}

// expectStatementList scripts provider verification and the statement list, which may be followed by a by-ID lookup.
func (pt *planTest) expectStatementList(stmts ...[]any) {
	pt.expectVerifiedProvider(pgssSource, pgssColumns111)
	pt.expectStatementRead(planStatementListPattern).WillReturnRows(statementRows(stmts...)).RowsWillBeClosed()
}

func (pt *planTest) expectStatements(stmts ...[]any) {
	pt.expectStatementList(stmts...)
	pt.mock.ExpectRollback()
}

// expectStatementsRoleChecked is expectStatements for plan_all_statements: between the view detection and the list it
// scripts the role-safety check, which reports unsafeRole ("" means the monitoring role is safe to widen to).
func (pt *planTest) expectStatementsRoleChecked(unsafeRole string, stmts ...[]any) {
	pt.expectVerifiedProvider(pgssSource, pgssColumns111)
	pt.mock.ExpectQuery(`pg_has_role\(current_user`).
		WillReturnRows(sqlmock.NewRows([]string{"role"}).AddRow(unsafeRole))
	pt.expectStatementRead(planStatementListPattern).WillReturnRows(statementRows(stmts...)).RowsWillBeClosed()
	pt.mock.ExpectRollback()
}

func newStatementRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"rowId", "query", "database", "user", "sourceBytes", "roleAssumable", "roleOID", "verified"})
}

func emptyStatementRows(verified bool) *sqlmock.Rows {
	return newStatementRows().AddRow(nil, nil, nil, nil, nil, false, nil, verified)
}

// statementRows scripts the list query output. A statement tuple is Row ID, text, database, user and an optional fifth
// element (a bool) for the roleAssumable column and sixth element (an int) for the raw role OID.
func statementRows(stmts ...[]any) *sqlmock.Rows {
	if len(stmts) == 0 {
		return emptyStatementRows(true)
	}
	rows := newStatementRows()
	for _, s := range stmts {
		assumable := true
		if len(s) > 4 {
			assumable = s[4].(bool)
		}
		roleOID := 10
		if len(s) > 5 {
			roleOID = s[5].(int)
		}
		text, _ := s[1].(string)
		rows.AddRow(s[0], s[1], s[2], s[3], len(text), assumable, roleOID, true)
	}
	return rows
}

func (pt *planTest) handle(req funcapi.RawMethodRequest) *funcapi.FunctionResponse {
	req.Method = queryPlanMethodID
	return pt.router.HandleRaw(context.Background(), req)
}

// Statements of the scripted view: Row ID, text, database, user.
var (
	stmtJoin = []any{"[16384, 10, \"-42\", true]",
		"SELECT c.region, count(*), sum(o.total) FROM orders o JOIN customers c ON c.id = o.customer_id " +
			"WHERE o.status = $1 GROUP BY c.region ORDER BY 2 DESC LIMIT $2;", "shop", "app"}
	stmtUpdate = []any{"[16384, 10, \"7\", true]", "UPDATE orders SET status = $1 WHERE id = $2", "shop", "app"}
	stmtHidden = []any{"[16384, 11, \"8\", true]", "<insufficient privilege>", "shop", "other", true, 11}
	stmtNoDB   = []any{"[1, 10, \"9\", true]", "SELECT 1", nil, "app"}
	// pg_stat_statements keeps the literals of utility statements.
	stmtUtility = []any{"[16384, 10, \"5\", true]", "CREATE ROLE r PASSWORD 'secret'", "shop", "app"}
	// stmtOtherRole is a read statement whose role cannot act as the monitoring role (roleAssumable = false). The
	// default mode does not explain it; plan_all_statements widens to it only under a safe role.
	stmtOtherRole = []any{"[16384, 12, \"-7\", true]", stmtJoin[1], "shop", "other", false, 12}
)

func selectorOptions(t *testing.T, resp *funcapi.FunctionResponse) []funcapi.ParamOption {
	t.Helper()
	require.Len(t, resp.RequiredParams, 1)
	require.Equal(t, paramStatement, resp.RequiredParams[0].ID)
	return resp.RequiredParams[0].Options
}

func TestFuncQueryPlan_Info(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements(stmtHidden, stmtUpdate, stmtJoin, stmtNoDB, stmtUtility)

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Nil(t, resp.Data)
	assert.Empty(t, pt.databases, "an info request opens no plan connection")
	assert.Zero(t, pt.db.Stats().InUse, "an info request returns the pool connection")

	joinLabel := "shop · app · SELECT c.region, count(*), sum(o.total) FROM orders o JOIN customers c ON c.id = " +
		"o.customer_id WHERE o.status = $1 GROUP BY c.region ORDER BY 2 DESC LIMIT $2;"
	assert.Equal(t, []funcapi.ParamOption{
		{
			ID:       "WzE2Mzg0LCAxMSwgIjgiLCB0cnVlXQ",
			Name:     "shop · other · statement (not explained: " + reasonHiddenText + ")",
			Disabled: true,
		},
		{
			ID:       "WzE2Mzg0LCAxMCwgIjciLCB0cnVlXQ",
			Name:     "shop · app · UPDATE (not explained: " + reasonModifiesData + ")",
			Disabled: true,
		},
		{ID: "WzE2Mzg0LCAxMCwgIi00MiIsIHRydWVd", Name: joinLabel, Default: true},
		{
			ID:       "WzEsIDEwLCAiOSIsIHRydWVd",
			Name:     "unknown · app · SELECT (not explained: " + reasonNoDatabase + ")",
			Disabled: true,
		},
		{
			ID:       "WzE2Mzg0LCAxMCwgIjUiLCB0cnVlXQ",
			Name:     "shop · app · CREATE (not explained: " + reasonNotRead + ")",
			Disabled: true,
		},
	}, selectorOptions(t, resp))
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_Routes(t *testing.T) {
	joinText := strings.TrimSuffix(stmtJoin[1].(string), ";")
	tests := map[string]struct {
		version   string
		fixture   string
		params    string
		wantCalls []planCall
		wantHelp  string
	}{
		"PostgreSQL 16+ parses PREPARE, then explains with GENERIC_PLAN": {
			version: "170002",
			fixture: "pg17_generic_join.json",
			wantCalls: []planCall{
				{kind: "simple", sql: "BEGIN READ ONLY"},
				{kind: "query", sql: "SHOW server_version_num"},
				{kind: "query", sql: searchPathSQL, args: []string{"app", "shop"}},
				{kind: "query", sql: planSessionSQL, args: []string{"1000", "500", `"app", public`}},
				{kind: "parse", sql: "PREPARE netdata_query_plan AS " + joinText},
				{kind: "simple", sql: "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) " + joinText},
			},
			wantHelp: "Planned with EXPLAIN (GENERIC_PLAN) on PostgreSQL 17.",
		},
		"PostgreSQL 12-15 prepare the statement and explain EXECUTE with NULL arguments": {
			version: "130016",
			fixture: "pg13_prepare_join.json",
			params:  "2",
			wantCalls: []planCall{
				{kind: "simple", sql: "BEGIN READ ONLY"},
				{kind: "query", sql: "SHOW server_version_num"},
				{kind: "query", sql: searchPathSQL, args: []string{"app", "shop"}},
				{kind: "query", sql: planSessionSQL, args: []string{"1000", "500", `"app", public`}},
				{kind: "query", sql: "PREPARE netdata_query_plan AS " + joinText},
				{kind: "query", sql: preparedParamsSQL, args: []string{"netdata_query_plan"}},
				{kind: "query", sql: "EXPLAIN (FORMAT JSON, VERBOSE, SETTINGS) EXECUTE netdata_query_plan(NULL, NULL)"},
			},
			wantHelp: "Planned with PREPARE with plan_cache_mode = force_generic_plan on PostgreSQL 13.",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.plan, pt.conn.params = readPlanJSON(t, tc.fixture), tc.params
			pt.conn.version = tc.version
			listingVersion := "130016"
			if tc.version == "130016" {
				listingVersion = "170002"
			}
			pt.expectVersion(listingVersion)
			pt.expectStatements(stmtUpdate, stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, tc.wantCalls, pt.conn.calls)
			assert.True(t, pt.conn.closed)
			assert.Equal(t, []string{"shop"}, pt.databases)
			assert.Equal(t, []int{0}, pt.poolInUse, "the pool connection is released before the plan connection opens")

			assert.Equal(t, planData(joinPlanRows), resp.Data)
			assert.Equal(t, "rowId", resp.DefaultSortColumn)
			assert.Contains(t, resp.Help, tc.wantHelp)
			assert.Contains(t, resp.Help, `Database: shop. User: app. search_path: "app", public.`)
			assert.Len(t, selectorOptions(t, resp), 2)
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_RefreshListingVersion(t *testing.T) {
	pt := newPlanTest(t, Config{})
	req := funcapi.RawMethodRequest{Info: true}
	pt.expectVersion("110022")
	pt.mock.ExpectRollback()
	require.Equal(t, 503, pt.handle(req).Status)
	pt.expectVersion("170002")
	pt.expectStatements(stmtJoin)
	resp := pt.handle(req)
	require.Equal(t, 200, resp.Status, resp.Message)
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_TargetBelowMinimum(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.conn.version = "110022"
	pt.expectStatements(stmtJoin)
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 503, resp.Status, resp.Message)
	require.Contains(t, resp.Message, "PostgreSQL 11")
	require.Len(t, pt.conn.calls, 2)
	require.True(t, pt.conn.closed)
}

func TestFuncQueryPlan_RewrittenRowLock(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements([]any{"view-id", "SELECT id FROM reserved_orders", "shop", "app"})
	pt.conn.plan = `[{"Plan":{"Node Type":"Limit","Plans":[{"Node Type":"LockRows"}]}}]`
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 400, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "locks rows")
	assert.Empty(t, resp.Data)
}

func TestFuncQueryPlan_LegacyNullDomain(t *testing.T) {
	for _, code := range []string{"23502", "23514"} {
		t.Run(code, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("130016")
			pt.conn.version, pt.conn.params = "130016", "1"
			pt.conn.fail = map[string]error{"EXPLAIN": &pgconn.PgError{Code: code, SchemaName: "app", DataTypeName: "order_id", Message: "domain constraint violation"}}
			pt.expectStatements([]any{"domain-id", "SELECT $1::app.order_id", "shop", "app"})
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "NULL")
			assert.Empty(t, resp.Data)
		})
	}
}

func TestFuncQueryPlan_LegacyConstraintWithoutDomain(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("130016")
	pt.conn.version, pt.conn.params = "130016", "1"
	pt.conn.fail = map[string]error{"EXPLAIN": &pgconn.PgError{Code: "23514", Message: "application constraint"}}
	pt.expectStatements(stmtJoin)
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "application constraint")
	assert.NotContains(t, resp.Message, "NULL parameter")
}

func TestFuncQueryPlan_SelectStatement(t *testing.T) {
	joinID := statementOptionID(stmtJoin[0].(string))
	tests := map[string]struct {
		req        funcapi.RawMethodRequest
		lookup     []any // the statement found by ID outside the list; nil when the lookup is not expected
		lookupNone bool  // the lookup finds nothing
		wantStatus int
		wantMsg    string // a part of the error message
	}{
		"option ID as an argument": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + joinID},
			},
			wantStatus: 200,
		},
		"top-queries Row ID in the payload": {
			req: funcapi.RawMethodRequest{
				Payload: []byte(`{"selections":{"statement":["[16384, 10, \"-42\", true]"]}}`),
			},
			wantStatus: 200,
		},
		"statement outside the list": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(`[5, 10, "1", true]`)},
			},
			lookup:     []any{`[5, 10, "1", true]`, "SELECT * FROM orders", "shop", "app"},
			wantStatus: 200,
		},
		"statement no longer in the view": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(`[5, 10, "1", true]`)},
			},
			lookupNone: true,
			wantStatus: 404,
			wantMsg:    "no longer in pg_stat_statements",
		},
		"statement Netdata does not explain": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(stmtUpdate[0].(string))},
			},
			wantStatus: 400,
			wantMsg:    reasonModifiesData,
		},
		"invalid ID": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:not*base64"},
			},
			wantStatus: 400,
			wantMsg:    "not a statement ID",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatementList(stmtUpdate, stmtJoin)
			switch {
			case tc.lookup != nil:
				pt.expectStatementRead(planStatementByIDPattern, tc.lookup[0]).
					WillReturnRows(statementRows(tc.lookup)).RowsWillBeClosed()
			case tc.lookupNone:
				pt.expectStatementRead(planStatementByIDPattern, `[5, 10, "1", true]`).WillReturnRows(statementRows())
			}

			pt.mock.ExpectRollback()

			resp := pt.handle(tc.req)
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Zero(t, pt.db.Stats().InUse)
			if tc.wantStatus == 200 {
				assert.Len(t, selectorOptions(t, resp), 2)
				assert.Equal(t, []int{0}, pt.poolInUse, "the listing transaction releases its connection before the target dial")
			} else {
				assert.Empty(t, resp.RequiredParams)
				assert.Empty(t, pt.conn.calls)
			}
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_LongStatementPreview(t *testing.T) {
	id := `[5, 10, "301", true]`
	// The first result contains only the prefix returned by the listing query.
	prefix := "SELECT " + strings.Repeat(" ", maxQueryTextLength+1-len("SELECT "))
	row := func(sql string) []any { return []any{id, sql, "shop", "app"} }
	for _, tc := range []struct {
		name, suffix string
		info, auto   bool
		wantStatus   int
	}{
		{name: "info does not fetch full text", info: true, wantStatus: 200},
		{name: "selected candidate uses whole query", suffix: "id FROM orders", wantStatus: 200},
		{name: "locking suffix refuses before target dial", suffix: "id FROM orders FOR SHARE", wantStatus: 400},
		{name: "automatic selection skips a refused candidate", auto: true, suffix: "id FROM orders FOR SHARE", wantStatus: 200},
		{name: "candidate evicted before selection", wantStatus: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			pt.expectStatementRead(planStatementListPattern).WillReturnRows(statementRows(row(prefix), stmtJoin))
			req := funcapi.RawMethodRequest{Info: tc.info}
			if !tc.info {
				full := statementRows()
				if tc.suffix != "" {
					full = statementRows(row(prefix + tc.suffix))
				}
				pt.expectStatementRead(planStatementByIDPattern, id).WillReturnRows(full)
				if !tc.auto {
					req.Args = []string{"statement:" + statementOptionID(id)}
				}
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(req)
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			switch {
			case tc.info:
				opt := selectorOptions(t, resp)[0]
				assert.False(t, opt.Disabled)
				assert.Contains(t, opt.Name, "full text checked on selection")
				assert.Contains(t, opt.Name, id)
				assert.Empty(t, pt.databases)
			case tc.wantStatus != 200:
				assert.Empty(t, pt.databases)
			default:
				expectedText := prefix + tc.suffix
				if tc.auto {
					expectedText = strings.TrimSuffix(stmtJoin[1].(string), ";")
				}
				assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + expectedText})
			}
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_RolePrivilege(t *testing.T) {
	// EXPLAIN constant-folds IMMUTABLE functions and evaluates STABLE ones as the monitoring role while planning, before
	// the permission check. The default mode explains a statement only when its role can act as the monitoring role.
	// plan_all_statements widens this to any role, but only when the monitoring role itself is safe; when it is not, it
	// falls back to the default mode. The widening path re-checks the role on the plan connection before any EXPLAIN.
	tests := map[string]struct {
		planAll    bool
		unsafeRole string // the role-safety check result on the listing connection ("" means safe); scripted when planAll
		request    []any  // the statement a request names
		wantStatus int
		wantReason string // the reason on the requested statement's option; "" means it is selectable
		wantGuard  bool   // the plan connection runs the role guard before EXPLAIN
		wantPlan   bool   // a plan connection opens
	}{
		"default mode does not explain a non-assumable statement": {
			request: stmtOtherRole, wantStatus: 400, wantReason: reasonRolePrivilege,
		},
		"plan_all widens to a non-assumable statement under a safe role": {
			planAll: true, unsafeRole: "", request: stmtOtherRole,
			wantStatus: 200, wantReason: "", wantGuard: true, wantPlan: true,
		},
		"plan_all falls back to the default mode under an unsafe role": {
			planAll: true, unsafeRole: "netdata", request: stmtOtherRole,
			wantStatus: 400, wantReason: reasonPlanAllRole,
		},
		"an assumable statement still plans under an unsafe role": {
			planAll: true, unsafeRole: "netdata", request: stmtJoin,
			wantStatus: 200, wantReason: "", wantGuard: false, wantPlan: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := Config{}
			cfg.Functions.QueryPlan.PlanAllStatements = tc.planAll
			setup := func() *planTest {
				pt := newPlanTest(t, cfg)
				pt.expectVersion("170002")
				if tc.planAll {
					pt.expectStatementsRoleChecked(tc.unsafeRole, stmtJoin, stmtOtherRole)
				} else {
					pt.expectStatements(stmtJoin, stmtOtherRole)
				}
				return pt
			}
			infoTest := setup()
			info := infoTest.handle(funcapi.RawMethodRequest{Info: true})
			require.Equal(t, 200, info.Status, info.Message)
			require.NoError(t, infoTest.mock.ExpectationsWereMet())
			pt := setup()
			reqID := statementOptionID(tc.request[0].(string))
			resp := pt.handle(funcapi.RawMethodRequest{
				Args: []string{"statement:" + reqID},
			})
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)

			var opt *funcapi.ParamOption
			options := selectorOptions(t, info)
			for i, o := range options {
				if o.ID == reqID {
					opt = &options[i]
				}
			}
			require.NotNil(t, opt, "the requested statement is listed")
			assert.Equal(t, tc.wantReason != "", opt.Disabled)
			if tc.wantReason != "" {
				assert.Contains(t, opt.Name, tc.wantReason)
			}

			if !tc.wantPlan {
				assert.Empty(t, pt.conn.calls, "a refused statement opens no plan connection")
			} else {
				require.NotEmpty(t, pt.conn.calls)
				assert.True(t, pt.conn.closed)
				assert.Equal(t, tc.wantGuard, pt.conn.calls[0].sql == planRoleGuardSQL,
					"the role guard runs on the plan connection only for a widened statement")
				assert.Contains(t, pt.conn.calls[len(pt.conn.calls)-1].sql, "EXPLAIN")
			}
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_WidenedStatementRefusedWhenRoleTurnsUnsafe(t *testing.T) {
	// A race: a statement is widened at listing time (the role was safe), but the role is unsafe by the time the plan
	// connection re-checks it. The plan connection, not the listing, is authoritative, so it refuses before any EXPLAIN.
	cfg := Config{}
	cfg.Functions.QueryPlan.PlanAllStatements = true
	pt := newPlanTest(t, cfg)
	pt.conn.roleGuard = "netdata" // the plan connection reports the role as unsafe
	pt.expectVersion("170002")
	pt.expectStatementsRoleChecked("", stmtOtherRole) // safe at listing time

	resp := pt.handle(funcapi.RawMethodRequest{
		Args: []string{"statement:" + statementOptionID(stmtOtherRole[0].(string))},
	})

	require.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "refusing to plan")
	require.Len(t, pt.conn.calls, 1, "only the role guard runs; no statement is planned")
	assert.Equal(t, planRoleGuardSQL, pt.conn.calls[0].sql)
	assert.True(t, pt.conn.closed)
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_Disabled(t *testing.T) {
	// The Function is on by default; functions.query_plan.disabled turns it off, and a disabled Function runs no query.
	cfg := Config{}
	cfg.Functions.QueryPlan.Disabled = true
	pt := newPlanTest(t, cfg)

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})

	require.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "disabled")
	assert.Contains(t, resp.Message, "functions.query_plan.disabled")
	require.NoError(t, pt.mock.ExpectationsWereMet(), "a disabled Function runs no query")
}

func TestFuncQueryPlan_Errors(t *testing.T) {
	tests := map[string]struct {
		connectErr error
		fail       map[string]error
		plan       string // EXPLAIN output fixture
		wantStatus int
		wantMsg    string
	}{
		"connection refused": {
			connectErr: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "42501",
				Message:  `permission denied for database "shop"`,
			},
			wantStatus: 500,
			wantMsg:    `failed to connect to database "shop": FATAL: permission denied for database "shop"`,
		},
		"connection limit": {
			connectErr: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "53300",
				Message:  `too many connections for role "netdata"`,
			},
			wantStatus: 503,
			wantMsg:    `refused a connection to database "shop" because of a connection limit`,
		},
		"several statements": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "42601",
				Message: "cannot insert multiple commands into a prepared statement",
			}},
			wantStatus: 400,
			wantMsg:    "cannot insert multiple commands into a prepared statement",
		},
		"missing privilege": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "42501",
				Message: "permission denied for table orders",
			}},
			wantStatus: 400,
			wantMsg:    "permission denied for table orders",
		},
		"locked table": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "55P03",
				Message: `canceling statement due to lock timeout`,
			}},
			wantStatus: 503,
			wantMsg:    "locked",
		},
		"statement timeout": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "57014",
				Message: "canceling statement due to statement timeout",
			}},
			wantStatus: 504,
			wantMsg:    "timed out",
		},
		"data-modifying plan": {
			plan:       "pg17_update.json",
			wantStatus: 400,
			wantMsg:    reasonModifiesData,
		},
		"server error": {
			fail: map[string]error{"BEGIN": &pgconn.PgError{
				Code:    "XX000",
				Message: "internal error",
			}},
			wantStatus: 500,
			wantMsg:    "failed to start a read-only transaction",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.fail, pt.connectErr = tc.fail, tc.connectErr
			if tc.plan != "" {
				pt.conn.plan = readPlanJSON(t, tc.plan)
			}
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Equal(t, tc.connectErr == nil, pt.conn.closed, "an opened plan connection is closed")
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_Unavailable(t *testing.T) {
	tests := map[string]struct {
		cfg      Config
		notReady bool
		prepare  func(pt *planTest)
		wantMsg  string
	}{
		"collector initializing": {
			notReady: true,
			prepare:  func(*planTest) {},
			wantMsg:  "still initializing",
		},
		"PostgreSQL 11": {
			prepare: func(pt *planTest) {
				pt.expectVersion("110022")
				pt.mock.ExpectRollback()
			},
			wantMsg: "PostgreSQL 12 or later; this server runs PostgreSQL 11",
		},
		"no statistics extension": {
			prepare: func(pt *planTest) {
				pt.expectVersion("170002")
				pt.expectProvider(queryStatsSource{}, 0, 0, false)
				pt.mock.ExpectRollback()
			},
			wantMsg: "No query statistics extension",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, tc.cfg)
			tc.prepare(pt)
			if tc.notReady {
				pt.router = newRouter(testDeps{}, pt.router.cfg)
			}

			resp := pt.handle(funcapi.RawMethodRequest{
				Info: true,
			})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_RefusesUnverifiedProvider(t *testing.T) {
	type providerState struct {
		extensionOID, viewOID int
		selectable            bool
	}
	tests := []struct {
		name      string
		beforeOID int
		beforeACL bool
		recheck   *providerState
		wantMsg   string
	}{
		{
			name: "missing extension membership", beforeOID: 0,
			wantMsg: "to be a member view of the pg_stat_statements extension",
		},
		{
			name: "view-level SELECT denied", beforeOID: planProviderViewOID,
			wantMsg: "requires view-level SELECT",
		},
		{
			name: "membership lost before lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID, 0, false},
			wantMsg: "changed during discovery",
		},
		{
			name: "different view OID after lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID, planProviderViewOID + 1, true},
			wantMsg: "changed during discovery",
		},
		{
			name: "different extension OID after lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID + 1, planProviderViewOID, true},
			wantMsg: "changed during discovery",
		},
		{
			name: "view-level SELECT revoked before lock", beforeOID: planProviderViewOID, beforeACL: true,
			recheck: &providerState{planProviderExtensionOID, planProviderViewOID, false},
			wantMsg: "requires view-level SELECT",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectProvider(pgssSource, planProviderExtensionOID, tc.beforeOID, tc.beforeACL)
			if tc.recheck != nil {
				pt.expectProviderLock(pgssSource)
				pt.expectProvider(pgssSource, tc.recheck.extensionOID, tc.recheck.viewOID, tc.recheck.selectable)
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
			assert.Empty(t, pt.databases, "refusing the source prevents a target dial")
			assert.Zero(t, pt.db.Stats().InUse, "refusing the source returns the pool connection")
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_ListsNoStatementsFromVerifiedProvider(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements()

	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Empty(t, selectorOptions(t, resp))
	assert.Empty(t, pt.databases)
	assert.Zero(t, pt.db.Stats().InUse)
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_RefusesProviderInvalidAtStatementRead(t *testing.T) {
	const id = `[5, 10, "1", true]`
	tests := []struct {
		name       string
		byID       bool
		permission bool
	}{
		{name: "listing verification fails"},
		{name: "by-ID verification fails", byID: true},
		{name: "listing SELECT revoked", permission: true},
		{name: "by-ID SELECT revoked", byID: true, permission: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")

			var req funcapi.RawMethodRequest
			var read *sqlmock.ExpectedQuery
			if tc.byID {
				pt.expectStatementList(stmtJoin)
				req.Args = []string{"statement:" + statementOptionID(id)}
				read = pt.expectStatementRead(planStatementByIDPattern, id)
			} else {
				pt.expectVerifiedProvider(pgssSource, pgssColumns111)
				req.Info = true
				read = pt.expectStatementRead(planStatementListPattern)
			}
			if tc.permission {
				read.WillReturnError(&pgconn.PgError{Code: "42501", Message: "permission denied for view pg_stat_statements"})
			} else {
				read.WillReturnRows(emptyStatementRows(false)).RowsWillBeClosed()
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(req)
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
			assert.Contains(t, resp.Message, "view-level SELECT")
			if !tc.permission {
				assert.Contains(t, resp.Message, "extension membership")
				assert.Contains(t, resp.Message, "retry")
			}
			assert.Empty(t, resp.RequiredParams)
			assert.Empty(t, resp.Data)
			assert.Empty(t, pt.databases, "a refused read prevents a target dial")
			assert.Zero(t, pt.db.Stats().InUse)
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_DiscoversProviderIndependentlyOfTopQueries(t *testing.T) {
	pt := newPlanTest(t, Config{})
	expectSafeReadTransaction(pt.mock)
	expectStatsSource(pt.mock, pgssSource)
	expectViewColumns(pt.mock, pgssSource, pgssColumns111)
	pt.mock.ExpectRollback()

	params, err := pt.router.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	require.NotEmpty(t, params, "Top Queries has populated the provider and column cache")

	// The catalog now reports a preferred provider whose view cannot be verified.
	for _, info := range []bool{true, false} {
		pt.expectVersion("170002")
		pt.expectProvider(pgsmSource, planProviderExtensionOID, 0, false)
		pt.mock.ExpectRollback()

		resp := pt.handle(funcapi.RawMethodRequest{Info: info})
		require.Equal(t, 503, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, `"public"."pg_stat_monitor"`)
		assert.Empty(t, pt.databases)
		assert.Zero(t, pt.db.Stats().InUse)
	}
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_LegacyPgStatMonitorRoleOID(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("130016")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns11)
	pt.mock.ExpectQuery(`pg_stat_monitor\.pgsm_query_max_len`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))

	const id = `["shop", "app", "-42", true, "client", "127.0.0.1"]`
	const querySQL = `pg_catalog\.pg_has_role\(s\."roleOID", current_user, 'USAGE'\)` +
		planStatementDataJoinPattern + `json_build_array\(q\.k_datname, q\.k_userid, q\.k_queryid, q\.k_toplevel, ` +
		`q\.k_application_name, q\.k_client_ip\)::text AS "rowId".*q\.k_userid::pg_catalog\.oid AS "roleOID"`
	pt.expectStatementRead(querySQL).WillReturnRows(statementRows([]any{id, "SELECT 1", "shop", "app", true, 17123}))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 200, resp.Status, resp.Message)
	options := selectorOptions(t, resp)
	require.Len(t, options, 1)
	assert.Equal(t, statementOptionID(id), options[0].ID)
	assert.False(t, options[0].Disabled)
	assert.Zero(t, pt.db.Stats().InUse)
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_PgStatMonitorTruncation(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	// current_setting() would answer "1kB" for a byte setting; pg_settings keeps the number of bytes.
	pt.mock.ExpectQuery(`SELECT setting FROM pg_catalog\.pg_settings WHERE name = 'pg_stat_monitor\.pgsm_query_max_len'`).
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("40"))
	// A text of the given length in bytes.
	text := func(n int) string { return "SELECT " + strings.Repeat("x", n-len("SELECT ")) }
	pt.expectStatementRead(planStatementListPattern).WillReturnRows(statementRows(
		[]any{"[1]", text(40), "shop", "app"}, // at the limit
		[]any{"[2]", text(37), "shop", "app"}, // cut before a 4-byte character
		[]any{"[3]", text(36), "shop", "app"}, // shorter than any cut text
		[]any{"[4]", text(21), "shop", "app"},
	))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})
	require.Equal(t, 200, resp.Status, resp.Message)

	var truncated []bool
	for _, opt := range selectorOptions(t, resp) {
		truncated = append(truncated, strings.Contains(opt.Name, reasonTruncated))
	}
	assert.Equal(t, []bool{true, true, false, false}, truncated)
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestFuncQueryPlan_PgStatMonitorUnreadableLimit(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`pg_settings`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("2kB"))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})
	require.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "pg_stat_monitor.pgsm_query_max_len")
	require.NoError(t, pt.mock.ExpectationsWereMet())
}

func TestPlanHelp_Settings(t *testing.T) {
	plan := &explainPlan{
		settings: []planField{
			{key: "plan_cache_mode", value: "force_generic_plan"},
			{key: "search_path", value: `"app", public`},
			{key: "work_mem", value: "64MB"},
		},
	}
	stmt := &planStatement{
		text:     "SELECT 1",
		database: "shop",
		user:     "app",
	}

	help := planHelp(170002, stmt, `"app", public`, plan)
	assert.Contains(t, help, "search_path: \"app\", public.")
	assert.Contains(t, help, "Planner settings that differ from their defaults: work_mem = 64MB.")
}

func TestReplaceUserInSearchPath(t *testing.T) {
	tests := map[string]struct {
		path string
		role string
		want string
	}{
		"default path":            {path: `"$user", public`, role: "app", want: `"app", public`},
		"unquoted user":           {path: `$user,public`, role: "app", want: `"app", public`},
		"unquoted upper user":     {path: `$USER, public`, role: "app", want: `"app", public`},
		"quoted upper is literal": {path: `"$USER", public`, role: "app", want: `"$USER", public`},
		"role needing quote":      {path: `"$user", public`, role: `My "Role"`, want: `"My ""Role""", public`},
		"comma in a schema":       {path: `"a,b", "$user"`, role: "app", want: `"a,b", "app"`},
		"no user element":         {path: `sales, public`, role: "app", want: `sales, public`},
		"dropped role":            {path: `"$user", public`, role: "", want: `public`},
		"empty path":              {path: ``, role: "app", want: ``},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, replaceUserInSearchPath(tc.path, tc.role))
		})
	}
}
