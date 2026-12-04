// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
