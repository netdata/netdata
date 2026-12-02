// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"os"
	"path/filepath"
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
	calls  []planCall
	fail   map[string]error // a call whose SQL starts with the key fails with the error
	plan   string           // the EXPLAIN output
	params string           // the parameter count of the prepared statement
	closed bool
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
	mock       sqlmock.Sqlmock
	conn       *fakePlanConn
	connectErr error    // the error plan connections fail with
	databases  []string // the databases plan connections were opened to
}

func newPlanTest(t *testing.T, cfg Config) *planTest {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	pt := &planTest{
		mock: mock,
		conn: &fakePlanConn{
			plan:   readPlanJSON(t, "pg17_generic_join.json"),
			params: "0",
		},
	}
	deps := testDeps{
		db: db,
		connect: func(_ context.Context, database string) (PlanConn, error) {
			pt.databases = append(pt.databases, database)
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
	pt.mock.ExpectQuery(`SHOW server_version_num`).
		WillReturnRows(sqlmock.NewRows([]string{"server_version_num"}).AddRow(version))
}

// expectStatements scripts the statistics view detection and the statement list.
func (pt *planTest) expectStatements(stmts ...[]any) {
	expectStatsSource(pt.mock, pgssSource)
	expectViewColumns(pt.mock, pgssSource, pgssColumns111)
	pt.mock.ExpectQuery(`ORDER BY q\."totalTime" DESC NULLS LAST\s+LIMIT 500`).WillReturnRows(statementRows(stmts...))
}

func statementRows(stmts ...[]any) *sqlmock.Rows {
	rows := sqlmock.NewRows(append(append([]string{}, statementColumns...), "roleAssumable"))
	for _, s := range stmts {
		assumable := true
		if len(s) > 4 {
			assumable = s[4].(bool)
		}
		rows.AddRow(s[0], s[1], s[2], s[3], 1.5, assumable)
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
	stmtHidden = []any{"[16384, 11, \"8\", true]", "<insufficient privilege>", "shop", "other"}
	stmtNoDB   = []any{"[1, 10, \"9\", true]", "SELECT 1", nil, "app"}
	// pg_stat_statements keeps the literals of utility statements.
	stmtUtility = []any{"[16384, 10, \"5\", true]", "CREATE ROLE r PASSWORD 'secret'", "shop", "app"}
	// A read statement whose role the monitoring role cannot assume (5th element false). Its content is explainable,
	// so only the role guard keeps it from being planned.
	stmtUnassumable = []any{"[16384, 10, \"11\", true]", "SELECT * FROM audit_log", "shop", "admin", false}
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
	assert.Empty(t, pt.conn.calls, "an info request opens no plan connection")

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
			pt.expectVersion(tc.version)
			pt.expectStatements(stmtUpdate, stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, tc.wantCalls, pt.conn.calls)
			assert.True(t, pt.conn.closed)
			assert.Equal(t, []string{"shop"}, pt.databases)

			assert.Equal(t, planData(joinPlanRows), resp.Data)
			assert.Equal(t, "rowId", resp.DefaultSortColumn)
			assert.Contains(t, resp.Help, tc.wantHelp)
			assert.Contains(t, resp.Help, `Database: shop. User: app. search_path: "app", public.`)
			assert.Len(t, selectorOptions(t, resp), 2)
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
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
			pt.expectStatements(stmtUpdate, stmtJoin)
			switch {
			case tc.lookup != nil:
				pt.mock.ExpectQuery(`WHERE s\."rowId" = \$1`).
					WithArgs(tc.lookup[0]).
					WillReturnRows(statementRows(tc.lookup))
			case tc.lookupNone:
				pt.mock.ExpectQuery(`WHERE s\."rowId" = \$1`).WillReturnRows(statementRows())
			}

			resp := pt.handle(tc.req)
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Len(t, selectorOptions(t, resp), 2, "every data response carries the selector")
			if tc.wantStatus != 200 {
				assert.Empty(t, pt.conn.calls)
			}
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_RolePrivilege(t *testing.T) {
	// A statement whose role the monitoring role cannot assume is listed but not explained: EXPLAIN constant-folds
	// IMMUTABLE functions and evaluates STABLE functions as the monitoring role before the permission check, so
	// planning it could run its code with more privileges than the role that ran the statement.
	id := statementOptionID(stmtUnassumable[0].(string))

	t.Run("listed disabled with the role reason", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.expectVersion("170002")
		pt.expectStatements(stmtUnassumable, stmtJoin)

		resp := pt.handle(funcapi.RawMethodRequest{
			Info: true,
		})

		require.Equal(t, 200, resp.Status, resp.Message)
		opts := selectorOptions(t, resp)
		require.Len(t, opts, 2)
		assert.True(t, opts[0].Disabled, "a role-unsafe statement is not selectable")
		assert.Contains(t, opts[0].Name, reasonRolePrivilege)
		assert.False(t, opts[1].Disabled, "an assumable statement stays selectable")
	})

	t.Run("plan request refused without a connection", func(t *testing.T) {
		pt := newPlanTest(t, Config{})
		pt.expectVersion("170002")
		pt.expectStatements(stmtUnassumable, stmtJoin)

		resp := pt.handle(funcapi.RawMethodRequest{
			Args: []string{"statement:" + id},
		})

		require.Equal(t, 400, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, reasonRolePrivilege)
		assert.Empty(t, pt.conn.calls, "a role-unsafe statement opens no plan connection")
		require.NoError(t, pt.mock.ExpectationsWereMet())
	})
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
		cfg     Config
		prepare func(pt *planTest)
		wantMsg string
	}{
		"disabled": {
			cfg: Config{
				Functions: FunctionsConfig{
					QueryPlan: QueryPlanConfig{
						Disabled: true,
					},
				},
			},
			prepare: func(*planTest) {},
			wantMsg: "disabled",
		},
		"PostgreSQL 11": {
			prepare: func(pt *planTest) { pt.expectVersion("110022") },
			wantMsg: "PostgreSQL 12 or later; this server runs PostgreSQL 11",
		},
		"no statistics extension": {
			prepare: func(pt *planTest) {
				pt.expectVersion("170002")
				expectStatsSource(pt.mock)
			},
			wantMsg: "No query statistics extension",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, tc.cfg)
			tc.prepare(pt)

			resp := pt.handle(funcapi.RawMethodRequest{
				Info: true,
			})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			require.NoError(t, pt.mock.ExpectationsWereMet())
		})
	}
}

func TestFuncQueryPlan_PgStatMonitorTruncation(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	expectStatsSource(pt.mock, pgsmSource)
	expectViewColumns(pt.mock, pgsmSource, pgsmColumns24)
	// current_setting() would answer "1kB" for a byte setting; pg_settings keeps the number of bytes.
	pt.mock.ExpectQuery(`SELECT setting FROM pg_catalog\.pg_settings WHERE name = 'pg_stat_monitor\.pgsm_query_max_len'`).
		WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("40"))
	// A text of the given length in bytes.
	text := func(n int) string { return "SELECT " + strings.Repeat("x", n-len("SELECT ")) }
	pt.mock.ExpectQuery(`ORDER BY q\."totalTime" DESC`).WillReturnRows(statementRows(
		[]any{"[1]", text(40), "shop", "app"}, // at the limit
		[]any{"[2]", text(37), "shop", "app"}, // cut before a 4-byte character
		[]any{"[3]", text(36), "shop", "app"}, // shorter than any cut text
		[]any{"[4]", text(21), "shop", "app"},
	))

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
	expectStatsSource(pt.mock, pgsmSource)
	expectViewColumns(pt.mock, pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`pg_settings`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("2kB"))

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
		check:    checkStatement("SELECT 1"),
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
