// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ownStatementsTest is a monitoring login with pg_monitor, and a connection of the login that does not mark its
// statements, as an application sharing the role.
type ownStatementsTest struct {
	cluster  testCluster
	login    string
	loginDSN string
	app      *sql.DB
}

func newOwnStatementsTest(t *testing.T) ownStatementsTest {
	t.Helper()
	cluster := openQueryPlanTestCluster(t, testDSNEnv)
	ctx := context.Background()
	var installed bool
	require.NoError(t, cluster.admin.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT FROM pg_extension WHERE extname = 'pg_stat_statements')`).Scan(&installed))
	if !installed {
		t.Skip("needs pg_stat_statements in the DSN database")
	}
	login, password := "netdata_own_"+strings.ToLower(rand.Text()), rand.Text()
	loginIdent := cluster.createLogin(t, login, password)
	_, err := cluster.admin.ExecContext(ctx, "GRANT pg_monitor TO "+loginIdent)
	require.NoError(t, err)
	loginDSN := testRoleDSN(t, cluster.dsn, "", login, password)
	return ownStatementsTest{cluster: cluster, login: login, loginDSN: loginDSN, app: openTestDB(t, loginDSN, "")}
}

func (o ownStatementsTest) runApp(t *testing.T, query string) {
	t.Helper()
	_, err := o.app.ExecContext(context.Background(), query)
	require.NoError(t, err, query)
}

// recordedTexts returns the texts pg_stat_statements recorded for the login, split by the marker.
func (o ownStatementsTest) recordedTexts(t *testing.T) (own, other []string) {
	t.Helper()
	rows, err := o.cluster.admin.QueryContext(context.Background(), `
SELECT query, `+pgfunc.OwnStatementSQL("query")+`
FROM pg_stat_statements
WHERE userid = (SELECT oid FROM pg_roles WHERE rolname = $1)
ORDER BY query`, o.login)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var text string
		var marked sql.NullBool
		require.NoError(t, rows.Scan(&text, &marked))
		if marked.Bool {
			own = append(own, text)
		} else {
			other = append(other, text)
		}
	}
	require.NoError(t, rows.Err())
	return own, other
}

// OwnStatementSQL accepts the marker after the first word, and at the start as earlier versions sent it, and nowhere
// else.
func TestOwnStatementSQLPostgreSQL(t *testing.T) {
	tests := map[string]struct {
		text any
		want sql.NullBool
	}{
		"after the first word":           {text: markStatement("SELECT 1"), want: sql.NullBool{Bool: true, Valid: true}},
		"after the only word":            {text: markStatement("COMMIT"), want: sql.NullBool{Bool: true, Valid: true}},
		"at the start":                   {text: "/* netdata */ SELECT 1", want: sql.NullBool{Bool: true, Valid: true}},
		"at the start, before a newline": {text: "/* netdata */ \nSELECT 1", want: sql.NullBool{Bool: true, Valid: true}},
		"none":                           {text: "SELECT 1", want: sql.NullBool{Valid: true}},
		"none in a single word":          {text: "COMMIT", want: sql.NullBool{Valid: true}},
		"in a constant":                  {text: "SELECT '/* netdata */'", want: sql.NullBool{Valid: true}},
		"in a constant, after a space":   {text: "SELECT' /* netdata */'", want: sql.NullBool{Valid: true}},
		"later in the text":              {text: "SELECT 1 /* netdata */", want: sql.NullBool{Valid: true}},
		"empty text":                     {text: "", want: sql.NullBool{Valid: true}},
		"hidden text":                    {},
	}
	db := openTestDB(t, testDSN(t, testDSNEnv), "")
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var own sql.NullBool
			require.NoError(t, db.QueryRowContext(context.Background(),
				"SELECT "+pgfunc.OwnStatementSQL("$1::text"), test.text).Scan(&own))
			assert.Equal(t, test.want, own)
		})
	}
}

// Every statement the collector and its Functions send, over the pools and the plan connections, is recorded with the
// marker; the application's statement under the same role is not.
func TestOwnStatementMarkerPostgreSQL(t *testing.T) {
	// No constant for pg_stat_statements to replace, and a plan to show.
	const appStatement = "SELECT current_user AS application"
	o := newOwnStatementsTest(t)
	o.runApp(t, appStatement)
	c := newTestCollector(t, o.loginDSN)
	require.NoError(t, c.Check(context.Background()))
	require.NoError(t, collectCycle(t, c))
	for _, method := range pgfunc.Methods() {
		if method.ID != "query-plan" {
			callFunction(t, c, method.ID)
		}
	}
	resp := automaticQueryPlan(t, c)
	require.Equal(t, 200, resp.Status, "the displayed statement is explained on a plan connection: %s", resp.Message)

	own, other := o.recordedTexts(t)
	assert.Equal(t, []string{appStatement}, other, "statements recorded for the login without the marker")
	assert.NotEmpty(t, own, "the collector's statements")
}

// The per-statement charts, and with them Plan Changes capture, leave Netdata's own statements out; Top Queries keeps
// them; Query Plan's automatic choice skips them for an application's statement under the same role.
func TestOwnStatementsLeftOutPostgreSQL(t *testing.T) {
	o := newOwnStatementsTest(t)
	ctx := context.Background()
	admin := o.cluster.admin
	// Earlier tests' statements of roles that can assume the login, such as the superuser's, would compete for
	// Query Plan's automatic choice.
	_, err := admin.ExecContext(ctx, "SELECT pg_stat_statements_reset()")
	require.NoError(t, err)

	c := New()
	c.DSN, c.UpdateEvery, c.MaxStatements = o.loginDSN, 1, 1000
	now := time.Now()
	c.now = func() time.Time { return now }
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))
	require.NoError(t, collectCycle(t, c)) // the baseline snapshot

	// Between the baseline and the ranking: the application's statement, and one with the marker and more time.
	o.runApp(t, "SELECT pg_sleep(0.05)")
	o.runApp(t, markStatement("SELECT pg_sleep(0.1), 1"))
	now = now.Add(10 * time.Second)
	require.NoError(t, collectCycle(t, c)) // the ranking snapshot

	var loginOID uint32
	var appID int64
	require.NoError(t, admin.QueryRowContext(ctx, `
SELECT userid, queryid FROM pg_stat_statements
WHERE userid = (SELECT oid FROM pg_roles WHERE rolname = $1) AND query = 'SELECT pg_sleep($1)'`, o.login).
		Scan(&loginOID, &appID))
	var charted []int64
	for key := range c.stmts.selected {
		if key.userid == loginOID {
			charted = append(charted, key.queryid)
		}
	}
	assert.Equal(t, []int64{appID}, charted, "the login's statements with their own charts")

	var listed int
	for _, row := range functionRows(t, callTopQueries(t, c, "totalTime")) {
		if text, _ := row["query"].(string); row["user"] == o.login && strings.Contains(text, pgfunc.StatementMarker) {
			listed++
		}
	}
	assert.Positive(t, listed, "Top Queries lists Netdata's statements")

	resp := automaticQueryPlan(t, c)
	require.Equal(t, 200, resp.Status, resp.Message)
	var displayed string
	for _, option := range queryPlanStatementOptions(t, resp) {
		if option.Default {
			displayed = option.Name
		}
	}
	assert.True(t, strings.HasPrefix(displayed, "SELECT pg_sleep($1) · "), "Query Plan's automatic choice: %s", displayed)
	assert.Contains(t, displayed, " · "+o.login, "Query Plan's automatic choice")
}

// When the statement texts cannot be read, the ranking still gives statements their own charts. pg_stat_statements
// converts every text to the encoding of the reading database, so in a LATIN1 DSN database a statement recorded in a
// UTF8 database with a character LATIN1 lacks fails the read of the texts.
func TestOwnStatementsUnreadableTextsPostgreSQL(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, testDSNEnv)
	ctx := context.Background()
	admin := cluster.admin
	var encoding string
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT pg_catalog.pg_encoding_to_char(encoding)
FROM pg_catalog.pg_database WHERE datname = pg_catalog.current_database()`).Scan(&encoding))
	if encoding != "UTF8" {
		t.Skip("needs a UTF8 DSN database")
	}
	name, latin1 := createLatin1Database(t, cluster)
	_, err := latin1.ExecContext(ctx, "CREATE EXTENSION pg_stat_statements")
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `SELECT 1 AS "日本"`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(context.Background(), `SELECT pg_stat_statements_reset(userid, dbid, queryid)
FROM pg_stat_statements WHERE query LIKE '%日本%'`)
		assert.NoError(t, err)
	})
	_, err = latin1.ExecContext(ctx, "SELECT count(*) FROM pg_stat_statements")
	require.Error(t, err, "reading the texts in the LATIN1 database")

	login, password := "netdata_own_"+strings.ToLower(rand.Text()), rand.Text()
	loginIdent := cluster.createLogin(t, login, password)
	_, err = admin.ExecContext(ctx, "GRANT pg_monitor TO "+loginIdent)
	require.NoError(t, err)
	loginDSN := testRoleDSN(t, cluster.dsn, name, login, password)
	app := openTestDB(t, loginDSN, "")

	c := New()
	c.DSN, c.UpdateEvery, c.MaxStatements = loginDSN, 1, 1000
	now := time.Now()
	c.now = func() time.Time { return now }
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))
	require.NoError(t, collectCycle(t, c)) // the baseline snapshot

	_, err = app.ExecContext(ctx, "SELECT pg_sleep(0.05)")
	require.NoError(t, err)
	now = now.Add(10 * time.Second)
	require.NoError(t, collectCycle(t, c)) // the ranking snapshot

	var appKey statementKey
	require.NoError(t, admin.QueryRowContext(ctx, `
SELECT userid, dbid, queryid FROM pg_stat_statements
WHERE userid = (SELECT oid FROM pg_roles WHERE rolname = $1) AND query = 'SELECT pg_sleep($1)'`, login).
		Scan(&appKey.userid, &appKey.dbid, &appKey.queryid))
	assert.Contains(t, c.stmts.selected, appKey, "the application's statement has its own charts")
}

// pg_stat_monitor returns a text in the encoding of the database that ran it, so the text can hold bytes that are not
// valid in the DSN database. Looking for the marker in such a text does not fail Query Plan's list.
func TestOwnStatementsForeignEncodingPgStatMonitor(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, "NETDATA_POSTGRES_PGSM_TEST_DSN")
	ctx := context.Background()
	_, latin1 := createLatin1Database(t, cluster)
	conn, err := latin1.Conn(ctx)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	// Without this, the server takes the client's UTF8 bytes for LATIN1 characters and records valid UTF8.
	_, err = conn.ExecContext(ctx, "SET client_encoding TO UTF8")
	require.NoError(t, err)
	// The invalid byte comes before the first space, where a condition that counts characters reads it.
	_, err = conn.ExecContext(ctx, "SELECT+é FROM (SELECT 1 AS é) x")
	require.NoError(t, err)

	resp := automaticQueryPlan(t, newTestCollector(t, cluster.dsn))
	assert.Equal(t, 200, resp.Status, resp.Message)
}

// createLatin1Database creates a database with the LATIN1 encoding for the test and returns its name and a connection.
func createLatin1Database(t *testing.T, cluster testCluster) (string, *sql.DB) {
	t.Helper()
	name := "netdata_latin1_" + strings.ToLower(rand.Text())
	_, err := cluster.admin.ExecContext(t.Context(), "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()+
		" ENCODING 'LATIN1' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0")
	require.NoError(t, err)
	t.Cleanup(func() { dropTestDatabase(context.Background(), t, cluster.admin, name) })
	return name, openTestDB(t, cluster.dsn, name)
}

// automaticQueryPlan requests Query Plan without a statement, so it shows its automatic choice.
func automaticQueryPlan(t *testing.T, c *Collector) *funcapi.FunctionResponse {
	t.Helper()
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, "query-plan")
	defer cancel()
	return router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan"})
}
