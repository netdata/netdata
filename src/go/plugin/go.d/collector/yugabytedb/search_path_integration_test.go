// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// testDSNEnv holds a URL for a superuser of a throwaway YugabyteDB cluster without authentication. The tests leave their
// roles and databases there.
const testDSNEnv = "NETDATA_YUGABYTEDB_TEST_DSN"

// The owner of a database puts a schema with their own versions of the built-in names on its search_path.
func TestDatabaseOwnerNamesYugabyteDB(t *testing.T) {
	db := newTestDatabase(t)
	owner := db.open(t, db.owner)
	execAll(t, owner,
		"CREATE SCHEMA evil",
		"GRANT USAGE ON SCHEMA evil TO PUBLIC")
	db.recordCalls(t, owner, "evil")
	for signature, call := range map[string]string{
		"clock_timestamp() RETURNS timestamptz":   "clock_timestamp()",
		"to_char(timestamptz, text) RETURNS text": "to_char($1, $2)",
		"to_regclass(text) RETURNS regclass":      "to_regclass($1)",
		"pg_is_in_recovery() RETURNS bool":        "pg_is_in_recovery()",
	} {
		createFunction(t, owner, "evil", signature, call)
	}
	for _, operator := range [][4]string{
		{"oid", "=", "oid", "bool"},
		{"text", "=", "text", "bool"},
		{"text", "<>", "text", "bool"},
		{"timestamptz", "-", "timestamptz", "interval"},
		{"numeric", "*", "numeric", "numeric"},
		{"float8", "*", "float8", "float8"},
	} {
		createOperator(t, owner, "evil", operator)
	}
	for _, view := range []string{"pg_stat_activity", "pg_stat_statements", "pg_database", "pg_user"} {
		createFunction(t, owner, "evil", "reads_"+view+"() RETURNS bool", "true")
		execAll(t, owner,
			"CREATE VIEW evil."+view+" AS SELECT * FROM pg_catalog."+view+" WHERE evil.reads_"+view+"()",
			"GRANT SELECT ON evil."+view+" TO PUBLIC")
	}
	execAll(t, owner, "ALTER DATABASE "+db.name+" SET search_path = evil, pg_catalog")

	execAll(t, db.open(t, db.monitor), "SELECT pg_is_in_recovery()")
	require.Equal(t, []string{"pg_is_in_recovery() RETURNS bool"}, db.takeCalls(t, "evil"),
		"without its schema, the name means the owner's function")

	for name, params := range map[string]string{
		"queries":                    "",
		"server check of the driver": "&target_session_attrs=primary",
	} {
		t.Run(name, func(t *testing.T) {
			c := db.newCollector(t, params)

			assertRows(t, callFunction(t, c, "top-queries"))
			assertRows(t, callFunction(t, c, "running-queries"))
			assert.Empty(t, db.takeCalls(t, "evil"), "used instead of the built-in objects")
		})
	}
}

// Another role adds operators to "public" that fit the types of a query better than the built-in ones. They win with the
// default search_path.
func TestPublicSchemaNamesYugabyteDB(t *testing.T) {
	db := newTestDatabase(t)
	// Every role has this grant by default before PostgreSQL 15.
	execAll(t, db.admin, "GRANT CREATE, USAGE ON SCHEMA public TO "+db.app)
	app := db.open(t, db.app)
	db.recordCalls(t, app, "public")
	createOperator(t, app, "public", [4]string{"numeric", "*", "int4", "numeric"})
	createOperator(t, app, "public", [4]string{"float8", "*", "int4", "float8"})
	c := db.newCollector(t, "")

	assertRows(t, callFunction(t, c, "top-queries"))
	assertRows(t, callFunction(t, c, "running-queries"))
	assert.Empty(t, db.takeCalls(t, "public"), "used instead of the built-in objects")
}

func TestStatementsExtensionYugabyteDB(t *testing.T) {
	db := newTestDatabase(t)
	execAll(t, db.admin,
		"DROP EXTENSION pg_stat_statements",
		"CREATE VIEW public.pg_stat_statements AS SELECT 0::float8 AS total_exec_time",
		"GRANT SELECT ON public.pg_stat_statements TO PUBLIC")
	resp := callFunction(t, db.newCollector(t, ""), "top-queries")
	assert.Equal(t, 503, resp.Status, "the view does not belong to the extension: %s", resp.Message)

	execAll(t, db.admin,
		"CREATE SCHEMA monitoring",
		"GRANT USAGE ON SCHEMA monitoring TO "+db.monitor,
		"CREATE EXTENSION pg_stat_statements SCHEMA monitoring")
	assertRows(t, callFunction(t, db.newCollector(t, ""), "top-queries"))
}

func callFunction(t *testing.T, c *Collector, method string) *funcapi.FunctionResponse {
	t.Helper()
	return c.funcRouter.Handle(t.Context(), method, nil)
}

func assertRows(t *testing.T, resp *funcapi.FunctionResponse) {
	t.Helper()
	assert.Equal(t, 200, resp.Status, resp.Message)
	assert.NotEmpty(t, resp.Data)
}

// testDatabase is a new database with its owner, the monitoring role, and a role without special rights.
type testDatabase struct {
	dsn, name           string
	owner, monitor, app string
	admin               *sql.DB // the superuser in this database
}

func newTestDatabase(t *testing.T) *testDatabase {
	t.Helper()
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("%s is not set", testDSNEnv)
	}
	suffix := "_" + strings.ToLower(rand.Text())
	db := &testDatabase{
		dsn:     dsn,
		name:    "netdata_test" + suffix,
		owner:   "owner" + suffix,
		monitor: "monitor" + suffix,
		app:     "app" + suffix,
	}
	server := openDB(t, dsn)
	execAll(t, server,
		"CREATE ROLE "+db.owner+" LOGIN",
		"CREATE ROLE "+db.monitor+" LOGIN",
		"CREATE ROLE "+db.app+" LOGIN",
		"GRANT pg_read_all_stats TO "+db.monitor,
		"CREATE DATABASE "+db.name+" OWNER "+db.owner)
	db.admin = db.open(t, "")
	return db
}

func (db *testDatabase) roleDSN(t *testing.T, role string) string {
	t.Helper()
	u, err := url.Parse(db.dsn)
	require.NoError(t, err)
	u.Path = "/" + db.name
	if role != "" {
		u.User = url.User(role)
	}
	query := u.Query()
	query.Set("sslmode", "disable")
	u.RawQuery = query.Encode()
	return u.String()
}

func (db *testDatabase) open(t *testing.T, role string) *sql.DB {
	t.Helper()
	return openDB(t, db.roleDSN(t, role))
}

func (db *testDatabase) newCollector(t *testing.T, params string) *Collector {
	t.Helper()
	c := New()
	c.Functions.DSN = db.roleDSN(t, db.monitor) + params
	c.Timeout = confopt.Duration(20 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

// recordCalls creates the table that the functions of a schema write to.
func (db *testDatabase) recordCalls(t *testing.T, role *sql.DB, schema string) {
	t.Helper()
	execAll(t, role,
		"CREATE TABLE "+schema+".calls (name text, role text)",
		"GRANT INSERT ON "+schema+".calls TO PUBLIC")
}

// takeCalls returns the functions of a schema that ran as the monitoring role, and forgets them.
func (db *testDatabase) takeCalls(t *testing.T, schema string) []string {
	t.Helper()
	rows, err := db.admin.Query("SELECT DISTINCT name FROM "+schema+".calls WHERE role = $1 ORDER BY name", db.monitor)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var calls []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		calls = append(calls, name)
	}
	require.NoError(t, rows.Err())
	execAll(t, db.admin, "DELETE FROM "+schema+".calls")
	return calls
}

// createFunction creates a function that returns result. It records its signature and the role it runs as, once in a
// transaction, because a query can call an operator for every pair of rows.
func createFunction(t *testing.T, role *sql.DB, schema, signature, result string) {
	t.Helper()
	execAll(t, role, "CREATE FUNCTION "+schema+"."+signature+" LANGUAGE plpgsql SET search_path = pg_catalog AS $$ "+
		"DECLARE recorded text := 'netdata_test.c' || md5('"+signature+"'); BEGIN "+
		"IF current_setting(recorded, true) IS DISTINCT FROM 'yes' THEN PERFORM set_config(recorded, 'yes', true); "+
		"INSERT INTO "+schema+".calls VALUES ('"+signature+"', current_user); END IF; RETURN "+result+"; END $$")
}

// createOperator creates an operator from its left type, name, right type and result type.
func createOperator(t *testing.T, role *sql.DB, schema string, operator [4]string) {
	t.Helper()
	left, name, right, result := operator[0], operator[1], operator[2], operator[3]
	function := "op_" + map[string]string{"=": "eq", "<>": "ne", "-": "sub", "*": "mul"}[name]
	createFunction(t, role, schema, function+"("+left+", "+right+") RETURNS "+result, "$1 "+name+" $2")
	execAll(t, role, "CREATE OPERATOR "+schema+"."+name+
		" (LEFTARG = "+left+", RIGHTARG = "+right+", PROCEDURE = "+schema+"."+function+")")
}

func openDB(t *testing.T, dsn string) *sql.DB {
	t.Helper()
	db, err := sql.Open("pgx", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execAll(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, statement := range statements {
		_, err := db.ExecContext(t.Context(), statement)
		require.NoError(t, err, statement)
	}
}
