// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testDSNEnv = "NETDATA_POSTGRES_TEST_DSN"

type testCluster struct {
	dsn      string
	admin    *sql.DB
	database string
	version  int
}

// testDSN returns the DSN in the environment variable env, or skips the test when it is not set.
func testDSN(t *testing.T, env string) string {
	t.Helper()
	dsn := os.Getenv(env)
	if dsn == "" {
		t.Skipf("%s must name an isolated test cluster; dbtest/run.sh starts one", env)
	}
	return dsn
}

// newTestCollector returns an initialized collector for dsn, cleaned up with the test.
func newTestCollector(t *testing.T, dsn string) *Collector {
	t.Helper()
	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func openQueryPlanTestCluster(t *testing.T, dsnEnv string) testCluster {
	t.Helper()
	cluster := openTestCluster(t, dsnEnv)
	if cluster.version < 120000 {
		t.Skip("Query Plan requires PostgreSQL 12 or later")
	}
	return cluster
}

func openTestCluster(t *testing.T, dsnEnv string) testCluster {
	t.Helper()
	dsn := testDSN(t, dsnEnv)
	cluster := testCluster{dsn: dsn, admin: openTestDB(t, dsn, "")}
	require.NoError(t, cluster.admin.QueryRowContext(t.Context(),
		`SELECT current_database(), current_setting('server_version_num')::int`,
	).Scan(&cluster.database, &cluster.version))
	return cluster
}

func (c testCluster) createLogin(t *testing.T, name, password string) string {
	t.Helper()
	ident := pgx.Identifier{name}.Sanitize()
	// Fixture passwords come from rand.Text, which returns only base32 characters.
	_, err := c.admin.ExecContext(t.Context(), "CREATE ROLE "+ident+" LOGIN PASSWORD '"+password+"'")
	require.NoError(t, err, "create the test role")
	t.Cleanup(func() {
		_, err := c.admin.Exec("DROP ROLE " + ident)
		assert.NoError(t, err)
	})
	return ident
}

func (c testCluster) createDatabase(t *testing.T, name string) string {
	t.Helper()
	ident := pgx.Identifier{name}.Sanitize()
	_, err := c.admin.ExecContext(t.Context(), "CREATE DATABASE "+ident)
	require.NoError(t, err, "create the test database")
	t.Cleanup(func() {
		_, err := c.admin.Exec("DROP DATABASE " + ident)
		assert.NoError(t, err)
	})
	return ident
}

func testRoleDSN(t *testing.T, dsn, database, role, password string) string {
	t.Helper()
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		u.User = url.UserPassword(role, password)
		query := u.Query()
		query.Del("user")
		query.Del("password")
		if database != "" {
			u.Path = "/" + database
			query.Del("dbname")
			query.Del("database")
		}
		u.RawQuery = query.Encode()
		return u.String()
	}
	// The generated identifiers and password consist solely of identifier-safe characters.
	if database != "" {
		dsn += " dbname=" + database
	}
	return dsn + " user=" + role + " password=" + password
}

// testDatabaseDSN returns dsn with another database.
func testDatabaseDSN(t *testing.T, dsn, database string) string {
	t.Helper()
	if strings.Contains(dsn, "://") {
		return uriWithDatabase(dsn, database)
	}
	dsn, ok := keywordDSNWithDatabase(dsn, database)
	require.True(t, ok)
	return dsn
}

func queryPlanStatementOptions(t *testing.T, response *funcapi.FunctionResponse) []funcapi.ParamOption {
	t.Helper()
	for _, param := range response.RequiredParams {
		if param.ID == "statement" {
			return param.Options
		}
	}
	t.Fatal("query-plan response omitted the statement selector")
	return nil
}

func openTestDB(t *testing.T, dsn, dbname string) *sql.DB {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	if dbname != "" {
		cfg.Database = dbname
	}
	db := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.PingContext(context.Background()))
	return db
}

// dropTestDatabase drops a test database together with its sessions. DROP DATABASE ... WITH (FORCE) needs
// PostgreSQL 13; on 12 the sessions are terminated first.
func dropTestDatabase(ctx context.Context, t *testing.T, db *sql.DB, name string) {
	t.Helper()
	var version int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&version))
	if version >= 130000 {
		_, err := db.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		require.NoError(t, err)
		return
	}
	_, err := db.ExecContext(ctx,
		`SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DROP DATABASE IF EXISTS "+name)
	require.NoError(t, err)
}

// newPoolTestCollector returns a collector for the test cluster that has collected once.
func newPoolTestCollector(t *testing.T) *Collector {
	t.Helper()
	c := newTestCollector(t, testDSN(t, testDSNEnv))
	require.NoError(t, collectCycle(t, c))
	return c
}
