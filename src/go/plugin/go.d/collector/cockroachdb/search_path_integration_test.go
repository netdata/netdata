// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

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
)

// testDSNEnv holds a URL for the root user of a throwaway insecure CockroachDB cluster. The test leaves its users and its
// database there.
const testDSNEnv = "NETDATA_COCKROACHDB_TEST_DSN"

// The owner of a database puts a schema with their own versions of the built-in functions on its search_path.
func TestDatabaseOwnerNamesCockroachDB(t *testing.T) {
	dsn := os.Getenv(testDSNEnv)
	if dsn == "" {
		t.Skipf("%s is not set", testDSNEnv)
	}
	suffix := "_" + strings.ToLower(rand.Text())
	database, owner, monitor := "netdata_test"+suffix, "owner"+suffix, "monitor"+suffix
	execAll(t, openDB(t, dsn),
		"CREATE USER "+owner,
		"CREATE USER "+monitor,
		"GRANT SYSTEM VIEWACTIVITY TO "+monitor,
		"CREATE DATABASE "+database+" WITH OWNER "+owner)
	ownerDB := openDB(t, userDSN(t, dsn, owner, database))
	execAll(t, ownerDB,
		"CREATE SCHEMA evil",
		"GRANT USAGE ON SCHEMA evil TO PUBLIC",
		"CREATE TABLE evil.calls (name STRING, role STRING)",
		"GRANT INSERT ON evil.calls TO PUBLIC")
	for signature, result := range map[string]string{
		"clock_timestamp() RETURNS TIMESTAMPTZ":                       "pg_catalog.now()",
		"to_char(a TIMESTAMP, b STRING) RETURNS STRING":               "b",
		"to_char(a TIMESTAMPTZ, b STRING) RETURNS STRING":             "b",
		"regexp_replace(a STRING, b STRING, c STRING) RETURNS STRING": "a",
		"round(a FLOAT8) RETURNS FLOAT8":                              "a",
		"pg_is_in_recovery() RETURNS BOOL":                            "false",
	} {
		execAll(t, ownerDB, "CREATE FUNCTION evil."+signature+" VOLATILE LANGUAGE SQL AS $$ "+
			"INSERT INTO "+database+".evil.calls VALUES ('"+signature+"', current_user()); SELECT "+result+" $$")
	}
	admin := openDB(t, userDSN(t, dsn, "root", database))
	// The owner can do this since a version between 24.3 and 25.4. In older versions, only an administrator can.
	execAll(t, admin, "ALTER DATABASE "+database+" SET search_path = evil, pg_catalog")
	takeCalls := func(t *testing.T) []string {
		t.Helper()
		rows, err := admin.Query("SELECT DISTINCT name FROM evil.calls WHERE role = $1 ORDER BY name", monitor)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var calls []string
		for rows.Next() {
			var name string
			require.NoError(t, rows.Scan(&name))
			calls = append(calls, name)
		}
		require.NoError(t, rows.Err())
		execAll(t, admin, "DELETE FROM evil.calls WHERE true")
		return calls
	}

	execAll(t, openDB(t, userDSN(t, dsn, monitor, database)), "SELECT pg_is_in_recovery()")
	require.Equal(t, []string{"pg_is_in_recovery() RETURNS BOOL"}, takeCalls(t),
		"without its schema, the name means the owner's function")

	for name, params := range map[string]string{
		"queries":                    "",
		"server check of the driver": "&target_session_attrs=primary",
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Functions.DSN = userDSN(t, dsn, monitor, database) + params
			c.Timeout = confopt.Duration(5 * time.Second)
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())

			for _, method := range []string{"top-queries", "running-queries"} {
				resp := c.funcRouter.Handle(t.Context(), method, nil)
				assert.Equal(t, 200, resp.Status, "%s: %s", method, resp.Message)
				assert.NotEmpty(t, resp.Data, method)
			}
			assert.Empty(t, takeCalls(t), "used instead of the built-in functions")
		})
	}
}

func userDSN(t *testing.T, dsn, user, database string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.User, u.Path = url.User(user), "/"+database
	query := u.Query()
	query.Set("sslmode", "disable")
	u.RawQuery = query.Encode()
	return u.String()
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
