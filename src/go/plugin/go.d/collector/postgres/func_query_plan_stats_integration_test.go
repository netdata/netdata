// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPlanStatisticsViewPostgreSQL(t *testing.T) {
	for name, tc := range map[string]struct {
		provider string
		env      string
		version  string
	}{
		"pg_stat_statements": {
			provider: "pg_stat_statements",
			env:      queryPlanTestDSNEnv,
		},
		"pg_stat_monitor": {
			provider: "pg_stat_monitor",
			env:      "NETDATA_POSTGRES_PGSM_TEST_DSN",
			version:  "2.4",
		},
		"pg_stat_monitor_2.3": {
			provider: "pg_stat_monitor",
			env:      "NETDATA_POSTGRES_PGSM_TEST_DSN",
			version:  "2.3",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := openQueryPlanTestCluster(t, tc.env)
			testQueryPlanStatisticsView(t, cluster, tc.provider, tc.version)
		})
	}
}

func testQueryPlanStatisticsView(t *testing.T, cluster queryPlanTestCluster, provider, apiVersion string) {
	t.Helper()
	ctx := context.Background()
	dsn, admin := cluster.dsn, cluster.admin

	olderAPI := apiVersion == "2.3"
	createProvider := "CREATE EXTENSION " + provider + " SCHEMA stats"
	if apiVersion != "" {
		var available bool
		require.NoError(t, admin.QueryRowContext(ctx, `
SELECT EXISTS (SELECT 1 FROM pg_available_extension_versions WHERE name = $1 AND version = $2)`,
			provider, apiVersion).Scan(&available))
		if !available {
			t.Skipf("needs the %s %s SQL interface", provider, apiVersion)
		}
		createProvider += " VERSION '" + apiVersion + "'"
	}
	if olderAPI {
		var preloaded bool
		require.NoError(t, admin.QueryRowContext(ctx,
			`SELECT current_setting('pg_stat_statements.max', true) IS NOT NULL`).Scan(&preloaded))
		if !preloaded {
			t.Skip("the co-installed provider test needs pg_stat_statements preloaded")
		}
	}

	name := "qp_listing_" + strings.ToLower(rand.Text())
	password := rand.Text()
	ident := cluster.createLogin(t, name, password)
	cluster.createDatabase(t, name)

	db := openTestDB(t, dsn, name)
	exec := func(t *testing.T, stmt string) {
		t.Helper()
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	for _, stmt := range []string{
		"CREATE SCHEMA stats",
		createProvider,
		"CREATE SCHEMA moved_stats",
		"GRANT USAGE ON SCHEMA stats, moved_stats TO " + ident,
		"GRANT SELECT ON stats." + provider + " TO " + ident,
		"CREATE SCHEMA sample",
		"CREATE TABLE sample.readings (value integer)",
		"INSERT INTO sample.readings VALUES (7)",
		"GRANT USAGE ON SCHEMA sample TO " + ident,
		"GRANT SELECT ON sample.readings TO " + ident,
		"ALTER ROLE " + ident + " IN DATABASE " + ident + " SET search_path = sample, public",
	} {
		exec(t, stmt)
	}
	if olderAPI {
		exec(t, "CREATE EXTENSION pg_stat_statements SCHEMA stats")
	}
	// Statements from earlier tests on the same cluster can evict the marker statement.
	exec(t, "SELECT stats."+provider+"_reset()")

	const relation = "sample.readings"
	const statement = "SELECT value FROM " + relation
	roleDSN := queryPlanTestRoleDSN(t, dsn, name, name, password)
	workload := openTestDB(t, roleDSN, "")
	var value int
	require.NoError(t, workload.QueryRowContext(ctx, statement).Scan(&value))
	require.Equal(t, 7, value)

	c := New()
	c.DSN = roleDSN
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
	// Keep the single Function session available for checking the same backend after each request.
	c.functionDB.SetMaxIdleConns(1)
	type sessionState struct {
		pid  int
		path string
	}
	readSession := func(t *testing.T) sessionState {
		t.Helper()
		var state sessionState
		require.NoError(t, c.functionDB.QueryRowContext(ctx,
			`SELECT pg_catalog.pg_backend_pid(), pg_catalog.current_setting('search_path')`).Scan(&state.pid, &state.path))
		return state
	}
	original := readSession(t)
	require.Equal(t, "sample, public", original.path)

	raw, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	info := func() *funcapi.FunctionResponse {
		return raw.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
	}
	topQuery := func(t *testing.T, role, text string) (rowID, queryID string) {
		t.Helper()
		resp := callTopQueries(t, c, "calls")
		rows := functionRows(t, resp)
		if provider == "pg_stat_monitor" {
			assert.Contains(t, resp.Columns, "cpuUserTime", "Top Queries uses pg_stat_monitor")
		}
		for _, row := range rows {
			if row["query"] == text && row["user"] == role && row["database"] == name {
				id, ok := row["rowId"].(string)
				require.True(t, ok)
				require.NotEmpty(t, id)
				queryID, _ := row["queryid"].(string)
				return id, queryID
			}
		}
		t.Fatalf("Top Queries did not attribute %q to %s in %s", text, role, name)
		return "", ""
	}
	checkPlan := func(t *testing.T, role, text, id string) {
		t.Helper()
		resp := info()
		require.Equal(t, 200, resp.Status, resp.Message)
		var selected string
		for _, option := range queryPlanStatementOptions(t, resp) {
			if option.Name == name+" · "+role+" · "+text {
				assert.False(t, option.Disabled, option.Name)
				selected = option.ID
				break
			}
		}
		require.Equal(t, base64.RawURLEncoding.EncodeToString([]byte(id)), selected,
			"Query Plan and Top Queries name the same statement")
		resp = raw.HandleRaw(ctx, funcapi.RawMethodRequest{
			Method: "query-plan",
			Args:   []string{"statement:" + selected, "plan:generic"},
		})
		rows := functionRows(t, resp)
		require.NotEmpty(t, rows)
		assert.Equal(t, relation, rows[0]["relation"])
		assert.Contains(t, resp.Help, "Recorded role: "+role+". Planning role: "+name+".")
		assert.True(t, strings.HasSuffix(resp.Help, "\nStatement: "+text), resp.Help)
		assert.Equal(t, original, readSession(t), "successful requests restore the same pooled session")
	}

	id, queryID := topQuery(t, name, statement)
	if olderAPI {
		for name, req := range map[string]funcapi.RawMethodRequest{
			"info":     {Method: "query-plan", Info: true},
			"explicit": {Method: "query-plan", Args: []string{"statement:" + id}},
		} {
			t.Run(name, func(t *testing.T) {
				resp := raw.HandleRaw(ctx, req)
				assert.Equal(t, 503, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, "pg_stat_monitor")
				assert.Contains(t, resp.Message, "2.4")
				assert.Nil(t, resp.Data)
			})
		}
		afterID, _ := topQuery(t, name, statement)
		assert.Equal(t, id, afterID, "Top Queries keeps the preferred provider's Row ID")
		return
	}
	if provider == "pg_stat_monitor" {
		otherRole := name + "_app"
		otherIdent := pgx.Identifier{otherRole}.Sanitize()
		exec(t, "CREATE ROLE "+otherIdent)
		t.Cleanup(func() {
			_, err := admin.ExecContext(ctx, "DROP ROLE "+otherIdent)
			assert.NoError(t, err)
		})
		exec(t, "GRANT pg_read_all_stats TO "+ident)
		exec(t, "GRANT "+ident+" TO "+otherIdent)
		exec(t, "ALTER ROLE "+otherIdent+" IN DATABASE "+ident+" SET search_path = sample, public")

		// Different text with the same PostgreSQL query ID makes each role's source SQL distinguishable.
		const otherStatement = "select value FROM " + relation
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, "SET LOCAL ROLE "+otherIdent)
		require.NoError(t, err)
		require.NoError(t, tx.QueryRowContext(ctx, otherStatement).Scan(&value))
		require.Equal(t, 7, value)
		require.NoError(t, tx.Commit())

		otherID, otherQueryID := topQuery(t, otherRole, otherStatement)
		require.NotEmpty(t, queryID)
		assert.Equal(t, queryID, otherQueryID)
		assert.NotEqual(t, id, otherID)
		checkPlan(t, name, statement, id)
		checkPlan(t, otherRole, otherStatement, otherID)
		return
	}

	checkPlan(t, name, statement, id)
	t.Run("extension relocation with warm Top Queries cache", func(t *testing.T) {
		exec(t, "ALTER EXTENSION pg_stat_statements SET SCHEMA moved_stats")
		checkPlan(t, name, statement, id)
	})
	exec(t, "ALTER EXTENSION pg_stat_statements SET SCHEMA stats")

	t.Run("column-only SELECT", func(t *testing.T) {
		// PostgreSQL 12's pg_stat_statements exposes total_time. Use the installed extension's column.
		var timeColumn string
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT attname
FROM pg_catalog.pg_attribute
WHERE attrelid = 'stats.pg_stat_statements'::pg_catalog.regclass
  AND attname IN ('total_exec_time', 'total_time') AND NOT attisdropped
ORDER BY attname
LIMIT 1`).Scan(&timeColumn))
		exec(t, "REVOKE SELECT ON stats.pg_stat_statements FROM PUBLIC, "+ident)
		exec(t, "GRANT SELECT (dbid, userid, queryid, query, calls, "+
			pgx.Identifier{timeColumn}.Sanitize()+") ON stats.pg_stat_statements TO "+ident)

		// Start a fresh collector so Top Queries discovers exactly the columns the grant exposes.
		c2 := New()
		c2.DSN = roleDSN
		require.NoError(t, c2.Init(ctx))
		t.Cleanup(func() { c2.Cleanup(ctx) })
		rows := functionRows(t, callTopQueries(t, c2, "calls"))
		require.NotEmpty(t, rows)
		assert.Contains(t, rows[0], "totalTime")
		assert.NotContains(t, rows[0], "rows")

		for _, req := range []funcapi.RawMethodRequest{
			{Method: "query-plan", Info: true},
			{Method: "query-plan", Args: []string{"statement:" + base64.RawURLEncoding.EncodeToString([]byte(id))}},
		} {
			resp := raw.HandleRaw(ctx, req)
			assert.Equal(t, 503, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "SELECT")
			assert.Nil(t, resp.Data)
			assert.Equal(t, original, readSession(t), "a listing failure restores the same pooled session")
		}

		exec(t, "GRANT SELECT ON stats.pg_stat_statements TO "+ident)
		checkPlan(t, name, statement, id)
	})
}
