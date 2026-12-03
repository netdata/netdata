// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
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
	kind string // "simple", "query", "row" or "parse"
	sql  string
	args []string
}

// fakePlanConn answers plan requests like a server would, recording each one.
type fakePlanConn struct {
	version    string
	calls      []planCall
	fail       map[string]error // a call whose SQL starts with the key fails with the error
	plan       string           // the EXPLAIN output
	params     string           // the parameter count of the prepared statement
	roleRow    []string         // the target role decision and the current recorded role name
	roleErr    error
	startup    []string // path, source and effective role
	database   []string // name and OID reported by the target
	pathRow    []string // optional catalog setting and its scope
	schemas    string   // effective PostgreSQL schema list
	closed     bool
	afterBegin func(context.Context)
}

func (c *fakePlanConn) do(kind, query string, args []string) ([]string, error) {
	c.calls = append(c.calls, planCall{
		kind: kind,
		sql:  query,
		args: args,
	})
	for prefix, err := range c.fail {
		if strings.HasPrefix(query, prefix) {
			return nil, err
		}
	}
	switch {
	case query == planStartupSQL:
		row := append([]string{c.version}, c.startup...)
		return append(row, c.database...), nil
	case strings.Contains(query, "pg_has_role"):
		return c.roleRow, c.roleErr
	case strings.HasPrefix(query, "EXPLAIN"):
		return []string{c.plan}, nil
	case query == searchPathSQL:
		if c.pathRow == nil {
			return nil, sql.ErrNoRows
		}
		return c.pathRow, nil
	case query == effectiveSchemasSQL:
		return []string{c.schemas}, nil
	case strings.Contains(query, "cardinality(parameter_types)"):
		return []string{c.params}, nil
	case query == planSessionSQL:
		return []string{"1000"}, nil
	}
	return nil, nil
}

func (c *fakePlanConn) SimpleQuery(ctx context.Context, sql string) ([]string, error) {
	rows, err := c.do("simple", sql, nil)
	if err == nil && c.afterBegin != nil && strings.HasPrefix(sql, "BEGIN ") {
		c.afterBegin(ctx)
	}
	return rows, err
}

func (c *fakePlanConn) Query(_ context.Context, sql string, args ...string) ([]string, error) {
	return c.do("query", sql, args)
}

func (c *fakePlanConn) QueryRow(_ context.Context, sql string, args ...string) ([]string, error) {
	return c.do("row", sql, args)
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

// pgx binds string slices to PostgreSQL text arrays.
type textArrayConverter struct{}

func (textArrayConverter) ConvertValue(v any) (driver.Value, error) {
	if ids, ok := v.([]string); ok {
		return ids, nil
	}
	return driver.DefaultParameterConverter.ConvertValue(v)
}

func newPlanTest(t *testing.T, cfg Config) *planTest {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.ValueConverterOption(textArrayConverter{}))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})

	pt := &planTest{
		db:   db,
		mock: mock,
		conn: &fakePlanConn{
			version:  "170002",
			plan:     readPlanJSON(t, "pg17_generic_join.json"),
			params:   "0",
			roleRow:  []string{"allowed", "app"},
			startup:  []string{planTestStartupPath, "default", "netdata"},
			database: []string{"shop", "16384", "73686f70"},
			schemas:  `["pg_catalog","app","public"]`,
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
	pt.expectListingSettings(version, "UTF8")
}

func (pt *planTest) expectListingSettings(version, encoding string) {
	expectSafeReadTransaction(pt.mock)
	pt.mock.ExpectQuery(regexp.QuoteMeta("SELECT current_setting('server_version_num'), current_setting('server_encoding')")).
		WillReturnRows(sqlmock.NewRows([]string{"version", "encoding"}).AddRow(version, encoding))
}

const planTestStartupPath = `"$user", public`

const (
	planProviderExtensionOID = 47000
	planProviderViewOID      = 48000
)

const statsReadSearchPathPattern = `^SET LOCAL search_path TO pg_catalog, pg_temp$`

func expectSafeReadTransaction(mock sqlmock.Sqlmock) {
	mock.ExpectBegin()
	mock.ExpectExec(statsReadSearchPathPattern).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("^" + planClientEncodingSQL + "$").WillReturnResult(sqlmock.NewResult(0, 0))
}

const planProviderMembershipPattern = `.*c\.relkind = 'v'.*pg_catalog\.pg_depend d ` +
	`.*d\.objid = c\.oid.*d\.refobjid = p\.oid.*d\.deptype = 'e'`

const planStatementReadVerificationPattern = `^WITH verified AS MATERIALIZED \(.*SELECT EXISTS \(.*` +
	`(?:pg_catalog\.)?has_table_privilege\(c\.oid, 'SELECT'\).* ` +
	preferredStatsProviderPattern + planProviderMembershipPattern +
	`.*p\.oid = \$1 AND p\.view_oid = \$2 AND p\.can_select.*AS ok`

const planStatementDataJoinPattern = ` FROM verified LEFT JOIN \(.*d\.oid AS "databaseOID".*`
const planStatementListPattern = `pg_catalog\.octet_length\(p\.text\) < pg_catalog\.octet_length\(s\."query"\)` + planStatementDataJoinPattern +
	`ORDER BY q\."totalTime" DESC NULLS LAST\s+LIMIT `
const planStatementIDsFilter = `WHERE s\."rowId" = ANY\(\$3::pg_catalog\.text\[\]\)`

func (pt *planTest) expectFullRead(ids ...string) *sqlmock.ExpectedQuery {
	return pt.expectStatementRead(`s\."unsupportedEncoding", false`+planStatementDataJoinPattern+planStatementIDsFilter, ids)
}

func (pt *planTest) expectStatementRead(statementPattern string, args ...driver.Value) *sqlmock.ExpectedQuery {
	query := planStatementReadVerificationPattern + `.*` + statementPattern + `.* ON verified\.ok LEFT JOIN monitor m ON true`
	return pt.mock.ExpectQuery(query).WithArgs(append([]driver.Value{planProviderExtensionOID, planProviderViewOID}, args...)...)
}

func (pt *planTest) expectRankedRead(limit int) *sqlmock.ExpectedQuery {
	return pt.expectStatementRead(planStatementListPattern + strconv.Itoa(limit) + `\b`)
}

func (pt *planTest) expectProvider(src queryStatsSource, extensionOID, viewOID int, selectable bool, version string) {
	rows := sqlmock.NewRows([]string{"extension_oid", "extname", "nspname", "view_oid", "can_select", "extversion"})
	if src.found() {
		rows.AddRow(extensionOID, string(src.name), src.schema, viewOID, selectable, version)
	}
	pt.mock.ExpectQuery(preferredStatsProviderPattern + planProviderMembershipPattern).
		WillReturnRows(rows).RowsWillBeClosed()
}

func (pt *planTest) expectProviderLock(src queryStatsSource) {
	lock := `LOCK TABLE "` + src.schema + `"."` + string(src.name) + `" IN ACCESS SHARE MODE`
	pt.mock.ExpectExec("^" + regexp.QuoteMeta(lock) + "$").WillReturnResult(sqlmock.NewResult(0, 0))
}

func (pt *planTest) expectVerifiedProvider(src queryStatsSource, view map[string]bool) {
	version := "1.11"
	if src.name == queryStatsSourcePgStatMonitor {
		version = "2.4"
	}
	pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true, version)
	pt.expectProviderLock(src)
	pt.expectProvider(src, planProviderExtensionOID, planProviderViewOID, true, version)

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
	pt.expectRankedRead(500).WillReturnRows(statementRows(stmts...)).RowsWillBeClosed()
}

func (pt *planTest) expectStatements(stmts ...[]any) {
	pt.expectStatementList(stmts...)
	pt.mock.ExpectRollback()
}

func newStatementRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"rowId", "query", "database", "user", "sourceBytes", "roleDecision", "roleOID", "databaseOID", "startupName", "verified", "unsupportedEncoding", "previewOnly"})
}

func emptyStatementRows(verified bool) *sqlmock.Rows {
	return newStatementRows().AddRow(nil, nil, nil, nil, nil, "missing", nil, nil, nil, verified, nil, nil)
}

// statementRows scripts the provider's Row ID, text, database, user, optional role decision and optional raw role OID.
func statementRows(stmts ...[]any) *sqlmock.Rows {
	if len(stmts) == 0 {
		return emptyStatementRows(true)
	}
	rows := newStatementRows()
	for _, s := range stmts {
		decision := "allowed"
		if len(s) > 4 {
			decision = s[4].(string)
		}
		roleOID := 10
		if len(s) > 5 {
			roleOID = s[5].(int)
		}
		text, _ := s[1].(string)
		var databaseOID driver.Value
		if s[2] != nil {
			databaseOID = 16384
		}
		partial := len(s) > 6 && s[6].(bool)
		rows.AddRow(s[0], s[1], s[2], s[3], len(text), decision, roleOID, databaseOID, s[2], true, nil, partial)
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
			"WHERE o.status = $1 AND o.customer_id > $2 GROUP BY c.region ORDER BY 2 DESC LIMIT 1;", "shop", "app"}
	stmtUpdate = []any{"[16384, 10, \"7\", true]", "UPDATE orders SET status = $1 WHERE id = $2", "shop", "app"}
	stmtHidden = []any{"[16384, 11, \"8\", true]", "<insufficient privilege>", "shop", "other", "denied", 11}
	stmtNoDB   = []any{"[1, 10, \"9\", true]", "SELECT 1", nil, "app"}
	// pg_stat_statements keeps the literals of utility statements.
	stmtUtility = []any{"[16384, 10, \"5\", true]", "CREATE ROLE r PASSWORD 'secret'", "shop", "app"}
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
		Args: []string{"statement:"},
	})
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Nil(t, resp.Data)
	assert.Empty(t, pt.databases, "an info request opens no plan connection")
	assert.Zero(t, pt.db.Stats().InUse, "an info request returns the pool connection")

	joinLabel := "shop · app · SELECT c.region, count(*), sum(o.total) FROM orders o JOIN customers c ON c.id = " +
		"o.customer_id WHERE o.status = $1 AND o.customer_id > $2 GROUP BY c.region O..."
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
		{ID: "WzE2Mzg0LCAxMCwgIi00MiIsIHRydWVd", Name: joinLabel},
		{
			ID:       "WzEsIDEwLCAiOSIsIHRydWVd",
			Name:     "unknown · app · statement (not explained: " + reasonNoDatabase + ")",
			Disabled: true,
		},
		{
			ID:       "WzE2Mzg0LCAxMCwgIjUiLCB0cnVlXQ",
			Name:     "shop · app · CREATE (not explained: " + reasonNotRead + ")",
			Disabled: true,
		},
	}, selectorOptions(t, resp))
}

func targetRoleCalls(version int, widen bool, roleOID string) []planCall {
	return []planCall{
		{kind: "simple", sql: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
		{kind: "simple", sql: planClientEncodingSQL},
		{kind: "row", sql: planStartupSQL},
		{kind: "simple", sql: catalogSearchPathSQL},
		{kind: "row", sql: targetRoleSQL(version, widen), args: []string{roleOID}},
	}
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
			wantCalls: append(targetRoleCalls(170002, false, "10"), []planCall{
				{kind: "row", sql: searchPathSQL, args: []string{"10"}},
				{kind: "query", sql: planSessionSQL, args: []string{"1000", "500", `"app", public`}},
				{kind: "row", sql: effectiveSchemasSQL},
				{kind: "parse", sql: "PREPARE netdata_query_plan AS " + joinText},
				{kind: "simple", sql: "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) " + joinText},
				{kind: "simple", sql: "ROLLBACK"},
			}...),
			wantHelp: "Planned with EXPLAIN (GENERIC_PLAN) on PostgreSQL 17.",
		},
		"PostgreSQL 12-15 prepare the statement and explain EXECUTE with NULL arguments": {
			version: "130016",
			fixture: "pg13_prepare_join.json",
			params:  "2",
			wantCalls: append(targetRoleCalls(130016, false, "10"), []planCall{
				{kind: "row", sql: searchPathSQL, args: []string{"10"}},
				{kind: "query", sql: planSessionSQL, args: []string{"1000", "500", `"app", public`}},
				{kind: "row", sql: effectiveSchemasSQL},
				{kind: "query", sql: "PREPARE netdata_query_plan AS " + joinText},
				{kind: "query", sql: preparedParamsSQL, args: []string{"netdata_query_plan"}},
				{kind: "query", sql: "EXPLAIN (FORMAT JSON, VERBOSE, SETTINGS) EXECUTE netdata_query_plan(NULL, NULL)"},
				{kind: "simple", sql: "DEALLOCATE netdata_query_plan"},
				{kind: "simple", sql: "ROLLBACK"},
			}...),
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

			assert.Len(t, resp.Data, len(joinPlanRows))
			assert.Contains(t, resp.Columns, "totalCost")
			assert.NotContains(t, resp.Columns, "selfCost")
			assert.NotContains(t, resp.Columns, "selfCostPct")
			assert.Equal(t, "rowId", resp.DefaultSortColumn)
			assert.Contains(t, resp.Help, tc.wantHelp)
			assert.Contains(t, resp.Help, "unknown parameter values")
			assert.Contains(t, resp.Help, "For placeholders such as $1, PostgreSQL infers the type from the recorded SQL. "+
				"A different type in the original statement can change the comparison operator and whether PostgreSQL uses an index.")
			assert.Contains(t, resp.Help, `Database: shop. Recorded role: app. Planning role: netdata. search_path: "app", public.`)
			assert.Len(t, selectorOptions(t, resp), 2)
		})
	}
}

func TestFuncQueryPlan_CleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		version, lastSQL string
		err              error
		status           int
	}{
		{"150000", "DEALLOCATE netdata_query_plan", errors.New("deallocation failed"), 500},
		{"150000", "DEALLOCATE netdata_query_plan", context.Canceled, 499},
		{"170000", "ROLLBACK", context.DeadlineExceeded, 504},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.version = tc.version
			pt.conn.fail = map[string]error{tc.lastSQL: tc.err}
			pt.expectVersion(tc.version)
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Empty(t, resp.Data)
			assert.Equal(t, tc.lastSQL, pt.conn.calls[len(pt.conn.calls)-1].sql)
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_SearchPath(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		startup []string
		setting []string
		role    string
		path    string
		source  string
		refusal string
	}{
		"vertical tab in PostgreSQL 16 identifier": {version: "160000", startup: []string{"$user\v,public", "default", "netdata"}, path: "$user\v,public", source: "server default"},
		"vertical tab after PostgreSQL 17 marker":  {version: "170000", startup: []string{"$user\v,public", "default", "netdata"}, path: "\"app\"\v,public", source: "server default"},
		"shared file":        {startup: []string{"public", "configuration file", "netdata"}, path: "public", source: "server configuration file"},
		"server argument":    {startup: []string{"public", "command line", "netdata"}, path: "public", source: "server command line"},
		"empty default":      {startup: []string{"", "default", "netdata"}, path: "(empty)", source: "server default"},
		"client override":    {startup: []string{"public", "client", "netdata"}, refusal: "Set search_path for the application role or database"},
		"unknown source":     {startup: []string{"public", "unknown", "netdata"}, refusal: "Set search_path for the application role or database"},
		"stale db setting":   {startup: []string{"public", "database", "netdata"}, refusal: "Set search_path for the application role or database"},
		"empty role setting": {startup: []string{"public", "user", "netdata"}, setting: []string{"", "role"}, path: "(empty)", source: "role"},
		"all roles":          {startup: []string{"public", "client", "netdata"}, setting: []string{"sales", "all roles"}, path: "sales", source: "all roles"},
		"role named $user":   {startup: []string{planTestStartupPath, "default", "netdata"}, role: "$user", refusal: "Set an explicit search_path"},
		"own $user role":     {startup: []string{planTestStartupPath, "default", "$user"}, role: "$user", path: planTestStartupPath, source: "server default"},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.startup, pt.conn.pathRow = tc.startup, tc.setting
			if tc.version != "" {
				pt.conn.version = tc.version
			}
			if tc.role != "" {
				pt.conn.roleRow[1] = tc.role
			}
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			if tc.refusal != "" {
				require.Equal(t, 400, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, tc.refusal)
				assert.Empty(t, resp.Data)
				assert.Equal(t, append(targetRoleCalls(170002, false, "10"), planCall{kind: "row", sql: searchPathSQL, args: []string{"10"}}), pt.conn.calls)
			} else {
				require.Equal(t, 200, resp.Status, resp.Message)
				assert.Contains(t, resp.Help, "search_path: "+tc.path+". Source: "+tc.source+".")
			}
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
}

func TestFuncQueryPlan_DatabaseStartupName(t *testing.T) {
	const latin1 = "caf\xe9"
	for _, tc := range []struct {
		name, listing, startup, target, targetStartup, wantLabel string
	}{
		{"same name rendered in different encodings", "café", latin1, latin1, latin1, "café"},
		{"name only legible on target", latin1, latin1, "café", latin1, "café"},
		{"database renamed with the same OID", "café", latin1, "newname", "newname", "newname"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			rows := newStatementRows().AddRow("[1]", "SELECT 1", tc.listing, "app", 8,
				"allowed", 10, 16384, []byte(tc.startup), true, nil, false)
			pt.expectRankedRead(500).WillReturnRows(rows)
			pt.mock.ExpectRollback()
			pt.conn.database = []string{tc.target, "16384", hex.EncodeToString([]byte(tc.targetStartup))}
			resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:[1]"}})
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Equal(t, []string{tc.startup}, pt.databases)
			assert.Contains(t, resp.Help, "Database: "+tc.wantLabel+".")
			assert.Contains(t, selectorOptions(t, resp)[0].Name, tc.wantLabel+" · app")
		})
	}
}

func TestFuncQueryPlan_TargetDatabaseMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, version, database string
		widen                   bool
	}{
		{"legacy route", "120000", "warehouse", false},
		{"legacy route after database recreation", "150000", "shop", true},
		{"native route after database recreation", "160000", "shop", false},
		{"native route with widening", "170000", "warehouse", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			cfg.Functions.QueryPlan.PlanAllStatements = tc.widen
			pt := newPlanTest(t, cfg)
			pt.expectVersion(tc.version)
			pt.expectStatements(stmtJoin)
			pt.conn.version = tc.version
			pt.conn.database = []string{tc.database, "20000", hex.EncodeToString([]byte(tc.database))}

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, `"shop" (OID 16384)`)
			assert.Contains(t, resp.Message, strconv.Quote(tc.database)+" (OID 20000)")
			assert.Empty(t, resp.Data)
			assert.Equal(t, []planCall{
				{kind: "simple", sql: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
				{kind: "simple", sql: planClientEncodingSQL},
				{kind: "row", sql: planStartupSQL},
			}, pt.conn.calls)
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_TargetDatabaseReadError(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{sql.ErrNoRows, 503},
		{context.Canceled, 499},
		{context.DeadlineExceeded, 504},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			pt.conn.fail = map[string]error{planStartupSQL: tc.err}
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			if tc.status == 503 {
				assert.Contains(t, resp.Message, `"shop"`)
				assert.Contains(t, resp.Message, "16384")
			}
			assert.Equal(t, []planCall{
				{kind: "simple", sql: "BEGIN ISOLATION LEVEL READ COMMITTED READ ONLY"},
				{kind: "simple", sql: planClientEncodingSQL},
				{kind: "row", sql: planStartupSQL},
			}, pt.conn.calls)
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_MetricsPriority(t *testing.T) {
	for _, tc := range []struct {
		name       string
		beforeDial bool
		wantStatus int
	}{
		{"sharing before dial", true, 503},
		{"sharing during BEGIN", false, 503},
		{"canceled during BEGIN", false, 499},
		{"deadline during BEGIN", false, 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.wantStatus == 504 {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 100*time.Millisecond)
				defer stop()
			}
			allowed := !tc.beforeDial
			deps := pt.router.deps.(testDeps)
			deps.planAllowed = func() bool { return allowed }
			pt.router.deps = deps
			pt.conn.afterBegin = func(ctx context.Context) {
				allowed = false
				switch tc.wantStatus {
				case 499:
					cancel()
				case 504:
					<-ctx.Done()
				}
			}
			resp := pt.router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: queryPlanMethodID})
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			if tc.wantStatus == 503 {
				assert.Contains(t, resp.Message, "metrics")
			}
			if tc.beforeDial {
				assert.Empty(t, pt.databases)
				return
			}
			require.Len(t, pt.conn.calls, 1)
			assert.True(t, strings.HasPrefix(pt.conn.calls[0].sql, "BEGIN "))
			assert.True(t, pt.conn.closed)
		})
	}
}

func TestFuncQueryPlan_SharedListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	deps := pt.router.deps.(testDeps)
	deps.usingMetrics = true // The listing borrowed metrics, but the live policy now allows a plan.
	pt.router.deps = deps
	for _, tc := range []struct {
		req    funcapi.RawMethodRequest
		status int
	}{
		{funcapi.RawMethodRequest{Info: true}, 200},
		{funcapi.RawMethodRequest{Args: []string{"statement:" + statementOptionID(stmtUpdate[0].(string))}}, 400},
		{funcapi.RawMethodRequest{}, 503},
	} {
		pt.expectVersion("170002")
		pt.expectStatements(stmtJoin, stmtUpdate)
		resp := pt.handle(tc.req)
		require.Equal(t, tc.status, resp.Status, resp.Message)
		assert.Empty(t, pt.databases)
		assert.Zero(t, pt.db.Stats().InUse)
	}
}

func TestFuncQueryPlan_TargetBelowMinimum(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.conn.version = "110022"
	pt.expectStatements(stmtJoin)
	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 503, resp.Status, resp.Message)
	require.Contains(t, resp.Message, "PostgreSQL 11")
	require.Len(t, pt.conn.calls, 3)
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

func TestFuncQueryPlan_PartitionPruning(t *testing.T) {
	const pruned = `{"Node Type":"Append","Subplans Removed":2}`
	for name, tc := range map[string]struct {
		version string
		root    string
		refused bool
	}{
		"legacy append":              {version: "120000", root: pruned, refused: true},
		"nested legacy merge append": {version: "150000", root: `{"Node Type":"Sort","Plans":[{"Node Type":"Merge Append","Subplans Removed":1},{"Node Type":"Append","Subplans Removed":0}]}`, refused: true},
		"zero removed":               {version: "150000", root: `{"Node Type":"Append","Subplans Removed":0}`},
		"no count":                   {version: "150000", root: `{"Node Type":"Merge Append"}`},
		"another node type":          {version: "150000", root: `{"Node Type":"Custom Scan","Subplans Removed":1}`},
		"native route":               {version: "160000", root: pruned},
	} {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.version, pt.conn.params = tc.version, "1"
			pt.conn.plan = `[{"Plan":` + tc.root + `}]`
			pt.expectVersion("170002")
			pt.expectStatements([]any{"partition-id", "SELECT id FROM readings WHERE id = $1", "shop", "app"})
			resp := pt.handle(funcapi.RawMethodRequest{})
			if tc.refused {
				require.Equal(t, 400, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, "omitted partition scans")
				assert.Contains(t, resp.Message, "complete generic plan")
				assert.Nil(t, resp.Data)
			} else {
				require.Equal(t, 200, resp.Status, resp.Message)
				assert.NotEmpty(t, resp.Data)
			}
		})
	}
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
	pt.conn.version, pt.conn.params = "130016", "2"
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
		"empty selections object omits the statement": {
			req:        funcapi.RawMethodRequest{Payload: []byte(`{"selections":{}}`)},
			wantStatus: 200,
		},
		"null selections envelope omits the statement": {
			req:        funcapi.RawMethodRequest{Payload: []byte(`{"selections":null}`)},
			wantStatus: 200,
		},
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
		"statement no longer in the view": {
			req: funcapi.RawMethodRequest{
				Args:    []string{"statement=" + statementOptionID(`[5, 10, "1", true]`)},
				Payload: []byte(`{"selections":{"statement":["` + joinID + `"]}}`),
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
		"statement text is hidden": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(stmtHidden[0].(string))},
			},
			wantStatus: 400,
			wantMsg:    reasonHiddenText,
		},
		"statement database no longer exists": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(stmtNoDB[0].(string))},
			},
			wantStatus: 400,
			wantMsg:    reasonNoDatabase,
		},
		"statement has no recorded role OID": {
			req: funcapi.RawMethodRequest{
				Args: []string{"statement:" + statementOptionID(`[5, 0, "0", true]`)},
			},
			lookup:     []any{`[5, 0, "0", true]`, "SELECT 0", "shop", "app", "missing", 0},
			wantStatus: 400,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectStatementList(stmtUpdate, stmtJoin, stmtHidden, stmtNoDB)
			switch {
			case tc.lookup != nil:
				pt.expectFullRead(tc.lookup[0].(string)).
					WillReturnRows(statementRows(tc.lookup)).RowsWillBeClosed()
			case tc.lookupNone:
				pt.expectFullRead(`[5, 10, "1", true]`).WillReturnRows(statementRows())
			}

			pt.mock.ExpectRollback()

			resp := pt.handle(tc.req)
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Zero(t, pt.db.Stats().InUse)
			if tc.wantStatus == 200 {
				assert.Len(t, selectorOptions(t, resp), 4)
				assert.Equal(t, []int{0}, pt.poolInUse, "the listing transaction releases its connection before the target dial")
			} else {
				assert.Empty(t, resp.RequiredParams)
				assert.Empty(t, pt.databases)
				assert.Empty(t, pt.conn.calls)
			}
		})
	}
}

func TestFuncQueryPlan_RefreshDisplayedStatement(t *testing.T) {
	var cfg Config
	cfg.Functions.TopQueries.Limit = 2
	pt := newPlanTest(t, cfg)
	const rawID = `[16384, 10, "1", true]`
	const subject = "SELECT * FROM orders"
	a := []any{rawID, subject, "shop", "app", "denied"}
	b := []any{"[2]", "SELECT * FROM customers", "shop", "app"}
	c := []any{"[3]", "SELECT * FROM suppliers", "shop", "app"}
	rank := func(first, second []any) {
		pt.expectVersion("170002")
		pt.expectVerifiedProvider(pgssSource, pgssColumns111)
		pt.expectRankedRead(2).WillReturnRows(statementRows(first, second))
	}
	selectID := func(id string) *funcapi.FunctionResponse {
		return pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + id}})
	}

	rank(a, b)
	pt.mock.ExpectRollback()
	resp := selectID(rawID)
	require.Equal(t, 200, resp.Status, resp.Message)
	displayed := funcapi.ParamOption{ID: statementOptionID(rawID), Name: "shop · app · " + subject}
	customers := funcapi.ParamOption{ID: statementOptionID("[2]"), Name: "shop · app · SELECT * FROM customers"}
	options := selectorOptions(t, resp)
	require.Equal(t, []funcapi.ParamOption{displayed, customers}, options)
	activeID := options[0].ID

	// The dashboard sends its current option ID on each refresh, even as the ranking changes.
	suppliers := funcapi.ParamOption{ID: statementOptionID("[3]"), Name: "shop · app · SELECT * FROM suppliers"}
	for range 2 {
		rank(b, c)
		pt.expectFullRead(rawID).WillReturnRows(statementRows(a))
		pt.mock.ExpectRollback()
		resp = selectID(activeID)
		require.Equal(t, 200, resp.Status, resp.Message)
		require.Contains(t, resp.Help, "Statement: "+subject)
		require.Contains(t, pt.conn.calls, planCall{kind: "simple", sql: "EXPLAIN (GENERIC_PLAN, FORMAT JSON, VERBOSE, SETTINGS) " + subject})
		options = selectorOptions(t, resp)
		require.Equal(t, []funcapi.ParamOption{customers, suppliers, displayed}, options)
		activeID = options[2].ID
	}

	rank(b, c)
	pt.mock.ExpectRollback()
	info := pt.handle(funcapi.RawMethodRequest{Info: true, Args: []string{"statement:" + activeID}})
	require.Equal(t, 200, info.Status, info.Message)
	assert.Equal(t, []funcapi.ParamOption{customers, suppliers}, selectorOptions(t, info))

	rank(b, c)
	pt.expectFullRead(rawID).WillReturnRows(statementRows())
	pt.mock.ExpectRollback()
	resp = selectID(activeID)
	require.Equal(t, 404, resp.Status, resp.Message)
	assert.Empty(t, resp.RequiredParams)
	assert.Len(t, pt.databases, 3, "eviction opens no target connection")
}

func TestFuncQueryPlan_RefusesSQLASCIIListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectListingSettings("170002", "SQL_ASCII")
	pt.mock.ExpectRollback()
	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "SQL_ASCII")
	assert.Empty(t, pt.databases)
}

func TestFuncQueryPlan_RefusesUnsupportedRecordedEncoding(t *testing.T) {
	for _, encoding := range []string{"SQL_ASCII", "LATIN1"} {
		t.Run(encoding, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
			pt.mock.ExpectQuery(`pg_stat_monitor\.pgsm_query_max_len`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
			rows := newStatementRows().AddRow("[1]", nil, "shop", "app", 50, "allowed", 10, 16384, "shop", true, encoding, nil)
			pt.expectRankedRead(500).WillReturnRows(rows)
			pt.mock.ExpectRollback()
			resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:[1]"}})
			require.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, encoding)
			assert.Empty(t, pt.databases)
		})
	}
}

func TestFuncQueryPlan_ListingSetupError(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.mock.ExpectBegin()
	pt.mock.ExpectExec(statsReadSearchPathPattern).WillReturnError(errors.New("search path setup failed"))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Info: true})
	require.Equal(t, 500, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "search path setup failed")
	assert.Zero(t, pt.db.Stats().InUse)
}

func TestFuncQueryPlan_ProviderLockErrors(t *testing.T) {
	for _, tc := range []struct {
		code, reason string
		status       int
		message      string
	}{
		{"57014", "canceling statement due to statement timeout", 504, "canceling statement due to statement timeout"},
		{"55P03", "canceling statement due to lock timeout", 503, "Retry after extension maintenance"},
		{"55000", "lock prerequisite failed", 500, "lock prerequisite failed"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectProvider(pgssSource, planProviderExtensionOID, planProviderViewOID, true, "1.11")
			pt.mock.ExpectExec("^LOCK TABLE ").WillReturnError(&pgconn.PgError{Code: tc.code, Message: tc.reason})
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{Info: true})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.message)
			assert.Empty(t, pt.databases)
			assert.Zero(t, pt.db.Stats().InUse)
		})
	}
}

type planConnectionAttempts struct {
	testDeps
	listing, target int
}

func (d *planConnectionAttempts) Conn(context.Context) (*sql.Conn, bool, error) {
	d.listing++
	return nil, false, ErrNotReady
}

func (d *planConnectionAttempts) ConnectDatabase(context.Context, string) (PlanConn, error) {
	d.target++
	return nil, ErrNotReady
}

func TestFuncQueryPlan_InvalidSelectionBeforeListing(t *testing.T) {
	tests := map[string]funcapi.RawMethodRequest{
		"null":                {Payload: []byte(`{"statement":null}`)},
		"null selection":      {Payload: []byte(`{"selections":{"statement":[null]}}`)},
		"blank":               {Payload: []byte(`{"statement":""}`)},
		"whitespace":          {Payload: []byte(`{"statement":"  "}`)},
		"blank selection":     {Payload: []byte(`{"selections":{"statement":[""]}}`)},
		"empty selection":     {Payload: []byte(`{"selections":{"statement":[]}}`)},
		"multiple selections": {Payload: []byte(`{"selections":{"statement":["[1]","[2]"]}}`)},
		"non-string":          {Payload: []byte(`{"statement":1}`)},
		"empty argument":      {Args: []string{"statement:"}},
		"empty equals argument overrides payload": {
			Args: []string{"statement="}, Payload: []byte(`{"selections":{"statement":["[1]"]}}`),
		},
		"equals argument containing colon": {Args: []string{"__job:primary", "statement=bad:id"}},
		"invalid base64":                   {Args: []string{"statement:not*base64"}},
		"invalid JSON":                     {Args: []string{"statement:[broken"}},
		"decoded ID is not an array":       {Args: []string{"statement:" + statementOptionID("not an array")}},
	}
	for name, req := range tests {
		t.Run(name, func(t *testing.T) {
			db := &planConnectionAttempts{}
			r := newRouter(db, Config{})
			req.Method = queryPlanMethodID
			resp := r.HandleRaw(t.Context(), req)
			assert.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "statement")
			assert.Zero(t, db.listing)
			assert.Zero(t, db.target)
		})
	}
}

func TestFuncQueryPlan_LongStatementPreview(t *testing.T) {
	id := `[5, 10, "301", true]`
	// The first result contains only the prefix returned by the listing query.
	prefix := "SELECT " + strings.Repeat(" ", maxQueryTextLength-len("SELECT "))
	for _, tc := range []struct {
		name, suffix string
		info, auto   bool
		negativeRole bool
		wantStatus   int
	}{
		{name: "info does not fetch full text", info: true, wantStatus: 200},
		{name: "selected candidate uses whole query", suffix: "id FROM orders", wantStatus: 200},
		{name: "negative role preview checks the full statement", negativeRole: true, suffix: "id FROM orders", wantStatus: 200},
		{name: "locking suffix refuses before target dial", suffix: "id FROM orders FOR SHARE", wantStatus: 400},
		{name: "negative role preview with row locking in full text", negativeRole: true, suffix: "id FROM orders FOR SHARE", wantStatus: 400},
		{name: "automatic selection skips a refused candidate", auto: true, suffix: "id FROM orders FOR SHARE", wantStatus: 200},
		{name: "automatic selection skips an evicted candidate", auto: true, wantStatus: 200},
		{name: "candidate evicted before selection", wantStatus: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			pt.expectVerifiedProvider(pgssSource, pgssColumns111)
			decision := "allowed"
			if tc.negativeRole {
				decision = "denied"
			}
			row := func(sql string) []any { return []any{id, sql, "shop", "app", decision} }
			pt.expectRankedRead(500).WillReturnRows(statementRows(append(row(prefix), 10, true), stmtJoin))
			req := funcapi.RawMethodRequest{Info: tc.info}
			if !tc.info {
				full := statementRows()
				if tc.suffix != "" {
					full = statementRows(row(prefix + tc.suffix))
				}
				pt.expectFullRead(id).WillReturnRows(full)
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
				if strings.HasSuffix(tc.suffix, "FOR SHARE") {
					assert.Contains(t, resp.Message, reasonLocksRows)
				}
			default:
				expectedText := prefix + tc.suffix
				if tc.auto {
					expectedText = strings.TrimSuffix(stmtJoin[1].(string), ";")
					options := resp.RequiredParams[0].RequiredParam()["options"].([]map[string]any)
					require.Len(t, options, 2)
					assert.Equal(t, true, options[0]["disabled"])
					assert.NotContains(t, options[0], "defaultSelected")
					if tc.suffix == "" {
						assert.Contains(t, options[0]["name"], "no longer in the statistics view")
					} else {
						assert.Contains(t, options[0]["name"], reasonLocksRows)
					}
					assert.Equal(t, statementOptionID(stmtJoin[0].(string)), options[1]["id"])
					assert.Equal(t, true, options[1]["defaultSelected"])
				} else {
					assert.Equal(t, funcapi.ParamOption{
						ID: statementOptionID(id), Name: "shop · app · SELECT ...",
					}, selectorOptions(t, resp)[0])
				}
				assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " + expectedText})
			}
		})
	}
}

func TestFuncQueryPlan_RolePrivilege(t *testing.T) {
	const rowID = `[16384, 12, "-7", true]`
	const subject = "SELECT 12 AS role_check_subject"
	tests := []struct {
		name            string
		widen           bool
		previewDecision string
		previewReason   string
		targetRow       []string
		targetErr       error
		wantStatus      int
	}{
		{
			name: "safe widening stays allowed on target", widen: true,
			previewDecision: "allowed", targetRow: []string{"allowed", "app"}, wantStatus: 200,
		},
		{
			name:            "default permission revoked on target",
			previewDecision: "allowed", targetRow: []string{"denied", "app"}, wantStatus: 400,
		},
		{
			name: "widening allowed on listing and refused on target", widen: true,
			previewDecision: "allowed", targetRow: []string{"unsafe", "app"}, wantStatus: 503,
		},
		{
			name: "negative preview checks target and refuses", previewReason: reasonRolePrivilege,
			previewDecision: "denied", targetRow: []string{"denied", "app"}, wantStatus: 400,
		},
		{
			name: "negative preview checks target and can plan", previewReason: reasonRolePrivilege,
			previewDecision: "denied", targetRow: []string{"allowed", "renamed"}, wantStatus: 200,
		},
		{
			name: "unsafe preview checks target and can plan", widen: true, previewReason: reasonPlanAllRole,
			previewDecision: "unsafe", targetRow: []string{"allowed", "app"}, wantStatus: 200,
		},
		{
			name:            "role missing on target",
			previewDecision: "allowed", targetRow: []string{"missing", ""}, wantStatus: 400,
		},
		{
			name:            "unknown decision refuses",
			previewDecision: "allowed", targetRow: []string{"unexpected", "app"}, wantStatus: 503,
		},
		{
			name:            "allowed requires a role name",
			previewDecision: "allowed", targetRow: []string{"allowed", ""}, wantStatus: 503,
		},
		{
			name:            "malformed decision refuses",
			previewDecision: "allowed", targetRow: []string{"allowed"}, wantStatus: 503,
		},
		{
			name:            "role query error refuses",
			previewDecision: "allowed", targetErr: errors.New("role query result is ambiguous"), wantStatus: 503,
		},
	}
	for _, version := range []int{130016, 170002} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			parseKind := "parse"
			roleOption := "SET"
			if version < 160000 {
				parseKind = "query"
				roleOption = "MEMBER"
			}
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					cfg := Config{}
					cfg.Functions.QueryPlan.PlanAllStatements = tc.widen
					row := []any{rowID, subject, "shop", "app", tc.previewDecision, 12}
					setup := func() *planTest {
						pt := newPlanTest(t, cfg)
						pt.expectVersion("170002")
						pt.expectStatements(row)
						return pt
					}

					infoTest := setup()
					info := infoTest.handle(funcapi.RawMethodRequest{Info: true})
					require.Equal(t, 200, info.Status, info.Message)
					options := selectorOptions(t, info)
					require.Len(t, options, 1)
					assert.Equal(t, statementOptionID(rowID), options[0].ID)
					assert.Equal(t, tc.previewReason != "", options[0].Disabled)
					if tc.previewReason != "" {
						assert.Contains(t, options[0].Name, tc.previewReason)
					}
					assert.Empty(t, infoTest.databases)

					pt := setup()
					pt.conn.version = strconv.Itoa(version)
					pt.conn.roleRow, pt.conn.roleErr = tc.targetRow, tc.targetErr
					resp := pt.handle(funcapi.RawMethodRequest{
						Args: []string{"statement:" + statementOptionID(rowID)},
					})
					require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
					assert.Equal(t, []string{"shop"}, pt.databases)
					assert.Equal(t, []int{0}, pt.poolInUse)
					assert.True(t, pt.conn.closed)
					wantSetup := targetRoleCalls(version, tc.widen, "12")
					require.GreaterOrEqual(t, len(pt.conn.calls), len(wantSetup))
					beforeDecision := pt.conn.calls[:len(wantSetup)]
					assert.Equal(t, wantSetup, beforeDecision)
					assert.Contains(t, beforeDecision[len(beforeDecision)-1].sql,
						`pg_catalog.pg_has_role(s."roleOID", m.effective_oid, '`+roleOption+`')`)
					for _, call := range beforeDecision {
						assert.NotEqual(t, "parse", call.kind)
						assert.NotContains(t, call.sql, "role_check_subject")
						for _, arg := range call.args {
							assert.NotContains(t, arg, "role_check_subject")
						}
					}
					if tc.wantStatus == 200 {
						assert.Contains(t, pt.conn.calls[len(wantSetup):],
							planCall{kind: parseKind, sql: "PREPARE netdata_query_plan AS " + subject})
						assert.Contains(t, resp.Help, `search_path: "`+tc.targetRow[1]+`", public.`)
						assert.Equal(t, []funcapi.ParamOption{{
							ID: statementOptionID(rowID), Name: "shop · " + tc.targetRow[1] + " · " + subject,
						}}, selectorOptions(t, resp))
					} else {
						assert.Len(t, pt.conn.calls, len(wantSetup), "no operations follow a target role refusal")
						assert.Empty(t, resp.Data)
					}
				})
			}
		})
	}
}

func TestFuncQueryPlan_AutomaticSelectionUsesRolePreview(t *testing.T) {
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectStatements(
		[]any{"[7]", "SELECT 7 AS negative_role_preview", "skipme", "other", "denied", 12},
		stmtJoin,
	)

	resp := pt.handle(funcapi.RawMethodRequest{})
	require.Equal(t, 200, resp.Status, resp.Message)
	options := selectorOptions(t, resp)
	require.Len(t, options, 2)
	assert.True(t, options[0].Disabled)
	wire := resp.RequiredParams[0].RequiredParam()["options"].([]map[string]any)
	assert.NotContains(t, wire[0], "defaultSelected")
	assert.Equal(t, true, wire[1]["defaultSelected"])
	assert.Equal(t, []string{"shop"}, pt.databases)
	assert.Contains(t, pt.conn.calls, planCall{kind: "parse", sql: "PREPARE netdata_query_plan AS " +
		strings.TrimSuffix(stmtJoin[1].(string), ";")})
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
}

func TestFuncQueryPlan_CanceledBeforeListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()

	for _, tc := range []struct {
		ctx    context.Context
		status int
	}{
		{canceled, 499},
		{expired, 504},
	} {
		resp := pt.router.HandleRaw(tc.ctx, funcapi.RawMethodRequest{Method: queryPlanMethodID})
		require.Equal(t, tc.status, resp.Status, resp.Message)
		assert.Nil(t, resp.Data)
	}
	assert.Empty(t, pt.databases)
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
		"target connection canceled": {
			connectErr: context.Canceled,
			wantStatus: 499,
			wantMsg:    "query canceled",
		},
		"target connection deadline": {
			connectErr: context.DeadlineExceeded,
			wantStatus: 504,
			wantMsg:    "query timed out",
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
		"connection limit at begin": {
			fail:       map[string]error{"BEGIN": &pgconn.PgError{Code: "53300"}},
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
		"encoding error on the target": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "22P05",
				Message: "character has no equivalent in the target encoding",
			}},
			wantStatus: 500,
			wantMsg:    "character has no equivalent in the target encoding",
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
			wantMsg:    "canceling statement due to statement timeout",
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
		})
	}
}

func TestFuncQueryPlan_FinalConnectionAttempt(t *testing.T) {
	for _, tc := range []struct {
		name, diagnostic string
		last             error
		status           int
	}{
		{"authentication", "authentication failed", &pgconn.PgError{Code: "28P01", Message: "authentication failed"}, 500},
		{"postgres cancellation", "canceled by database", &pgconn.PgError{Code: "57014", Message: "canceled by database"}, 504},
		{"endpoint timeout", "query timed out", context.DeadlineExceeded, 504},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			config, err := pgconn.ParseConfig("host=127.0.0.1,127.0.0.2 port=5432 sslmode=disable user=monitor dbname=shop")
			require.NoError(t, err)
			var attempts int
			config.DialFunc = func(context.Context, string, string) (net.Conn, error) {
				attempts++
				if attempts == 1 {
					return nil, &pgconn.PgError{Code: "53300", Message: "connection limit"}
				}
				return nil, tc.last
			}
			_, pt.connectErr = pgconn.ConnectConfig(t.Context(), config)
			require.Error(t, pt.connectErr)
			require.Equal(t, 2, attempts)
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)
			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.diagnostic)
			if tc.status == 500 {
				assert.Contains(t, resp.Message, "127.0.0.1")
				assert.Contains(t, resp.Message, "127.0.0.2")
			}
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
				pt.expectProvider(queryStatsSource{}, 0, 0, false, "")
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
			pt.expectProvider(pgssSource, planProviderExtensionOID, tc.beforeOID, tc.beforeACL, "1.11")
			if tc.recheck != nil {
				pt.expectProviderLock(pgssSource)
				pt.expectProvider(pgssSource, tc.recheck.extensionOID, tc.recheck.viewOID, tc.recheck.selectable, "1.11")
			}
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
			assert.Empty(t, pt.databases, "refusing the source prevents a target dial")
			assert.Zero(t, pt.db.Stats().InUse, "refusing the source returns the pool connection")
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
}

func TestFuncQueryPlan_RefusesProviderInvalidAtStatementRead(t *testing.T) {
	const id = `[5, 10, "1", true]`
	for _, tc := range []struct {
		name    string
		err     *pgconn.PgError
		message string
	}{
		{"verification failed", nil, "extension membership"},
		{"SELECT revoked", &pgconn.PgError{Code: "42501", Message: "permission denied for view pg_stat_statements"}, "view-level SELECT"},
		{"provider unavailable", &pgconn.PgError{Code: "55000", Message: "statistics are unavailable during maintenance"}, "is unavailable"},
		{"invalid encoding", &pgconn.PgError{Code: "22021", Message: `invalid byte sequence for encoding "UTF8": 0xff`}, "character encoding error (SQLSTATE 22021)"},
		{"untranslatable character", &pgconn.PgError{Code: "22P05", Message: `character has no equivalent in encoding "LATIN1"`}, "character encoding error (SQLSTATE 22P05)"},
	} {
		for _, route := range []string{"listing", "by-ID"} {
			t.Run(route+"/"+tc.name, func(t *testing.T) {
				pt := newPlanTest(t, Config{})
				pt.expectVersion("170002")

				var req funcapi.RawMethodRequest
				var read *sqlmock.ExpectedQuery
				if route == "by-ID" {
					pt.expectStatementList(stmtJoin)
					req.Args = []string{"statement:" + statementOptionID(id)}
					read = pt.expectFullRead(id)
				} else {
					pt.expectVerifiedProvider(pgssSource, pgssColumns111)
					req.Info = true
					read = pt.expectRankedRead(500)
				}
				if tc.err != nil {
					read.WillReturnError(tc.err)
				} else {
					read.WillReturnRows(emptyStatementRows(false)).RowsWillBeClosed()
				}
				pt.mock.ExpectRollback()

				resp := pt.handle(req)
				require.Equal(t, 503, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, `"extensions"."pg_stat_statements"`)
				assert.Contains(t, resp.Message, tc.message)
				if tc.err != nil {
					assert.Contains(t, resp.Message, tc.err.Message)
				} else {
					assert.Contains(t, resp.Message, "view-level SELECT")
					assert.Contains(t, resp.Message, "retry")
				}
				assert.Empty(t, resp.RequiredParams)
				assert.Empty(t, resp.Data)
				assert.Empty(t, pt.databases, "a refused read prevents a target dial")
				assert.Zero(t, pt.db.Stats().InUse)
			})
		}
	}
}

func TestFuncQueryPlan_InterruptionDuringStatisticsRead(t *testing.T) {
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer stop()

	source := statementSource{src: statsViewIdentity{queryStatsSource: pgssSource}}
	err := &pgconn.PgError{Code: "22021", Message: "invalid byte sequence"}
	for _, tc := range []struct {
		ctx    context.Context
		status int
	}{
		{canceled, 499},
		{expired, 504},
	} {
		resp := source.readError(tc.ctx, (Config{}).queryPlanTimeout(), err, "listing statements")
		assert.Equal(t, tc.status, resp.Status, resp.Message)
	}
}

func TestFuncQueryPlan_DiscoversProviderIndependentlyOfTopQueries(t *testing.T) {
	pt := newPlanTest(t, Config{})
	expectStatsSource(pt.mock, pgssSource)
	expectViewColumns(pt.mock, pgssSource, pgssColumns111)

	params, err := pt.router.MethodParams(context.Background(), topQueriesMethodID)
	require.NoError(t, err)
	require.NotEmpty(t, params, "Top Queries has populated the provider and column cache")

	// The catalog now reports a preferred provider whose view cannot be verified.
	for _, info := range []bool{true, false} {
		pt.expectVersion("170002")
		pt.expectProvider(pgsmSource, planProviderExtensionOID, 0, false, "2.4")
		pt.mock.ExpectRollback()

		resp := pt.handle(funcapi.RawMethodRequest{Info: info})
		require.Equal(t, 503, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, `"public"."pg_stat_monitor"`)
		assert.Empty(t, pt.databases)
		assert.Zero(t, pt.db.Stats().InUse)
	}
}

func TestFuncQueryPlan_UnsupportedPgStatMonitor(t *testing.T) {
	for _, version := range []string{"1.1", "2.3", "unknown"} {
		for _, widen := range []bool{false, true} {
			for name, req := range map[string]funcapi.RawMethodRequest{
				"info": {Info: true}, "automatic": {}, "by ID": {Args: []string{"statement:[1]"}},
			} {
				t.Run(version+"/widen="+strconv.FormatBool(widen)+"/"+name, func(t *testing.T) {
					cfg := Config{}
					cfg.Functions.QueryPlan.PlanAllStatements = widen
					pt := newPlanTest(t, cfg)
					pt.expectVersion("170002")
					pt.expectProvider(pgsmSource, planProviderExtensionOID, planProviderViewOID, true, version)
					pt.expectProviderLock(pgsmSource)
					pt.expectProvider(pgsmSource, planProviderExtensionOID, planProviderViewOID, true, version)
					pt.mock.ExpectRollback()

					resp := pt.handle(req)
					require.Equal(t, 503, resp.Status, resp.Message)
					assert.Contains(t, resp.Message, "pg_stat_monitor 2.4")
					assert.Contains(t, resp.Message, version)
					assert.Empty(t, pt.databases)
				})
			}
		}
	}
}

func TestFuncQueryPlan_PgStatMonitorProvenance(t *testing.T) {
	const id = `[5, 10, "7", true, "client", "127.0.0.1"]`
	const classifiedRows = `FROM "public"\."pg_stat_monitor" s WHERE s\.cmd_type OPERATOR\(pg_catalog\.<>\) 0 GROUP BY`
	pt := newPlanTest(t, Config{})
	pt.expectVersion("170002")
	pt.expectVerifiedProvider(pgsmSource, pgsmColumns24)
	pt.mock.ExpectQuery(`pg_stat_monitor\.pgsm_query_max_len`).WillReturnRows(sqlmock.NewRows([]string{"setting"}).AddRow("8192"))
	pt.expectStatementRead(classifiedRows + `.*ORDER BY q\."totalTime"`).WillReturnRows(emptyStatementRows(true))
	pt.expectStatementRead(classifiedRows+`.*`+planStatementIDsFilter, []string{id}).WillReturnRows(emptyStatementRows(true))
	pt.mock.ExpectRollback()

	resp := pt.handle(funcapi.RawMethodRequest{Args: []string{"statement:" + id}})
	require.Equal(t, 404, resp.Status, resp.Message)
	assert.Empty(t, pt.databases)
}

func TestFuncQueryPlan_PgStatMonitorMissingIdentityColumn(t *testing.T) {
	for _, column := range []string{"dbid", "queryid", "cmd_type"} {
		t.Run(column, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.expectVersion("170002")
			view := maps.Clone(pgsmColumns24)
			delete(view, column)
			pt.expectVerifiedProvider(pgsmSource, view)
			pt.mock.ExpectRollback()

			resp := pt.handle(funcapi.RawMethodRequest{Info: true})
			require.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, column)
			assert.Empty(t, pt.databases)
		})
	}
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
	pt.expectRankedRead(500).WillReturnRows(statementRows(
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
}

func TestPlanHelp_Settings(t *testing.T) {
	plan, err := parseExplainJSON([]byte(`[{"Plan":{"Node Type":"Result"},"Settings":{
		"work_mem":"64MB","plan_cache_mode":"force_generic_plan","search_path":"app, public","enable_seqscan":"off"
	}}]`))
	require.NoError(t, err)
	stmt := &planStatement{
		text:     "SELECT 1",
		database: "shop",
		user:     "app",
	}

	help := planHelp(170002, stmt, "monitor", planSearchPath{value: `"app", public`, source: "role"}, `["pg_catalog","app","public"]`, plan)
	assert.Contains(t, help, `search_path: "app", public. Source: role. Effective schemas: ["pg_catalog","app","public"].`)
	assert.Contains(t, help, "Planner settings that differ from their defaults: enable_seqscan = off, work_mem = 64MB.")
}

func TestReplaceUserInSearchPath(t *testing.T) {
	tests := map[string]struct {
		path string
		role string
		want string
	}{
		"default path":            {path: `"$user", public`, role: "app", want: `"app", public`},
		"unquoted user":           {path: `$user,public`, role: "app", want: `"app",public`},
		"unquoted upper user":     {path: `$USER, public`, role: "app", want: `"app", public`},
		"quoted upper is literal": {path: `"$USER", public`, role: "app", want: `"$USER", public`},
		"role needing quote":      {path: `"$user", public`, role: `My "Role"`, want: `"My ""Role""", public`},
		"comma in a schema":       {path: `"a,b", "$user"`, role: "app", want: `"a,b", "app"`},
		"no user element":         {path: `sales, public`, role: "app", want: `sales, public`},
		"quote in unquoted name":  {path: `a"b,$USER`, role: "app", want: `a"b,"app"`},
		"doubled quote and comma": {path: `"a"",b",$user`, role: "app", want: `"a"",b","app"`},
		"unicode identifiers":     {path: "\u00a0$user,$uſer", role: "app", want: "\u00a0$user,$uſer"},
		"empty path":              {path: ``, role: "app", want: ``},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := replaceUserInSearchPath(tc.path, tc.role, "netdata", pgVersion17)
			require.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
