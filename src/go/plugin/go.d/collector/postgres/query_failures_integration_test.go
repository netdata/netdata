// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"crypto/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Run against an isolated PostgreSQL cluster; this test creates a role and changes a built-in function's privileges.
// The WAL query fails, as it does on Aurora PostgreSQL without logical replication.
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
	cluster.createLogin(t, "netdata_query_failure", password)
	_, err := cluster.admin.ExecContext(t.Context(), `REVOKE EXECUTE ON FUNCTION pg_catalog.pg_current_wal_lsn() FROM PUBLIC`)
	require.NoError(t, err)
	allowQuery := func() {
		_, err := cluster.admin.Exec(`GRANT EXECUTE ON FUNCTION pg_catalog.pg_current_wal_lsn() TO PUBLIC`)
		require.NoError(t, err)
	}
	t.Cleanup(allowQuery)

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
	allowQuery()
	now = now.Add(2 * c.updateInterval())
	require.NoError(t, collectCycle(t, c))
	assert.Contains(t, committedSeries(c), "wal_writes")
}
