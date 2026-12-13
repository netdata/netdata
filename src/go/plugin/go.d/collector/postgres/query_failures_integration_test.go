// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Run against an isolated PostgreSQL cluster; this test creates a role and a schema. The role's search_path puts a
// pg_current_wal_lsn() that fails like Aurora PostgreSQL without logical replication before the built-in one.
func TestQueryFailurePostgreSQL(t *testing.T) {
	dsn := testDSN(t, testDSNEnv)
	cluster := testCluster{dsn: dsn, admin: openTestDB(t, dsn, "")}
	require.NoError(t, cluster.admin.QueryRowContext(t.Context(),
		`SELECT current_database(), current_setting('server_version_num')::int`,
	).Scan(&cluster.database, &cluster.version))
	if cluster.version < pgVersion10 {
		t.Skip("the WAL functions have their PostgreSQL 10 names")
	}

	password := rand.Text()
	role := cluster.createLogin(t, "netdata_query_failure", password)
	_, err := cluster.admin.ExecContext(t.Context(), `
CREATE SCHEMA netdata_aurora_standin;
CREATE FUNCTION netdata_aurora_standin.pg_current_wal_lsn() RETURNS pg_lsn LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'wal_level must be set to ''logical''' USING ERRCODE = '55000';
END $$;
GRANT USAGE ON SCHEMA netdata_aurora_standin TO `+role+`;
ALTER ROLE `+role+` SET search_path = netdata_aurora_standin, pg_catalog, public;`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := cluster.admin.Exec(`DROP SCHEMA netdata_aurora_standin CASCADE`)
		assert.NoError(t, err)
	})

	c := newTestCollector(t, testRoleDSN(t, dsn, "", "netdata_query_failure", password))
	now := time.Now()
	c.now = func() time.Time { return now }

	require.NoError(t, c.Check(t.Context()), "a failing query must not fail autodetection")
	now = now.Add(c.updateInterval())
	require.NoError(t, collectCycle(t, c))
	mx := committedSeries(c)
	assert.NotContains(t, mx, "wal_writes")
	for _, series := range []string{
		"server_connections_used",
		"server_uptime",
		"checkpoints_timed",
		"oldest_current_xid",
		"databases_count",
		seriesKey("db_numbackends", "database", cluster.database),
	} {
		assert.Contains(t, mx, series)
	}

	// The query recovers once the server answers it.
	_, err = cluster.admin.ExecContext(t.Context(), `DROP FUNCTION netdata_aurora_standin.pg_current_wal_lsn()`)
	require.NoError(t, err)
	now = now.Add(2 * c.updateInterval())
	require.NoError(t, collectCycle(t, c))
	assert.Contains(t, committedSeries(c), "wal_writes")
}
