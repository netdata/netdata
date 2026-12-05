// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const queryPlanTestDSNEnv = "NETDATA_POSTGRES_TEST_DSN"

type queryPlanTestCluster struct {
	dsn      string
	admin    *sql.DB
	database string
	version  int
}

func openQueryPlanTestCluster(t *testing.T, dsnEnv string) queryPlanTestCluster {
	t.Helper()
	dsn := os.Getenv(dsnEnv)
	if dsn == "" {
		t.Skipf("%s must name an isolated test cluster", dsnEnv)
	}
	cluster := queryPlanTestCluster{dsn: dsn, admin: openTestDB(t, dsn, "")}
	require.NoError(t, cluster.admin.QueryRowContext(t.Context(),
		`SELECT current_database(), current_setting('server_version_num')::int`,
	).Scan(&cluster.database, &cluster.version))
	if cluster.version < 120000 {
		t.Skip("Query Plan requires PostgreSQL 12 or later")
	}
	return cluster
}

func (c queryPlanTestCluster) createLogin(t *testing.T, name, password string) string {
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

func (c queryPlanTestCluster) createDatabase(t *testing.T, name string) string {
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

func queryPlanTestRoleDSN(t *testing.T, dsn, database, role, password string) string {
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
