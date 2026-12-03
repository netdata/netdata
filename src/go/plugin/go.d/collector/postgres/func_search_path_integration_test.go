// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryPlanSearchPathPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated pg_stat_statements test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	var version int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&version))
	if version < 120000 {
		t.Skip("Query Plan requires PostgreSQL 12 or later")
	}

	suffix, password := strings.ToLower(rand.Text()), rand.Text()
	app := "qp_path_app_" + suffix
	monitor := "qp_path_monitor_" + suffix
	database := "qp_path_" + suffix
	appIdent := pgx.Identifier{app}.Sanitize()
	monitorIdent := pgx.Identifier{monitor}.Sanitize()
	dbIdent := pgx.Identifier{database}.Sanitize()
	for _, role := range []string{appIdent, monitorIdent} {
		_, err := admin.ExecContext(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+password+"'")
		require.NoError(t, err, "create a test role")
		t.Cleanup(func() {
			_, err := admin.ExecContext(ctx, "DROP ROLE "+role)
			assert.NoError(t, err)
		})
	}
	_, err := admin.ExecContext(ctx, "CREATE DATABASE "+dbIdent)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP DATABASE "+dbIdent)
		assert.NoError(t, err)
	})
	db := openTestDB(t, dsn, database)
	exec := func(t *testing.T, sql string) {
		t.Helper()
		_, err := db.ExecContext(ctx, sql)
		require.NoError(t, err, sql)
	}

	const publicTable = "public.readings"
	appTable := appIdent + ".readings"
	for _, sql := range []string{
		"CREATE EXTENSION pg_stat_statements",
		"CREATE SCHEMA " + appIdent,
		"CREATE TABLE " + appTable + " (value integer)",
		"CREATE TABLE " + publicTable + " (value integer)",
		"INSERT INTO " + appTable + " VALUES (7)",
		"INSERT INTO " + publicTable + " VALUES (9)",
		"GRANT pg_read_all_stats TO " + monitorIdent,
		"GRANT " + monitorIdent + " TO " + appIdent,
		"GRANT USAGE ON SCHEMA " + appIdent + ", public TO " + appIdent + ", " + monitorIdent,
		"GRANT SELECT ON " + appTable + ", " + publicTable + " TO " + appIdent + ", " + monitorIdent,
	} {
		exec(t, sql)
	}

	const statement = "SELECT value FROM readings WHERE value = $1"
	// Give the qualified read a distinct query ID even though both reads resolve to the same table.
	qualified := "SELECT value FROM " + appTable + " WHERE value >= $1"
	appDSN := queryPlanTestRoleDSN(t, dsn, database, app, password)
	appDB := openTestDB(t, appDSN, "")
	workload, err := appDB.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = workload.Close() })
	_, err = workload.ExecContext(ctx, "SET search_path = "+appIdent+", public")
	require.NoError(t, err)
	for _, sql := range []string{statement, qualified} {
		var got int
		require.NoError(t, workload.QueryRowContext(ctx, sql, 7).Scan(&got))
		require.Equal(t, 7, got)
	}

	monitorDSN := queryPlanTestRoleDSN(t, dsn, database, monitor, password)
	monitorDB := openTestDB(t, monitorDSN, "")
	var startupPath, startupSource string
	require.NoError(t, monitorDB.QueryRowContext(ctx,
		`SELECT setting, source FROM pg_catalog.pg_settings WHERE name = 'search_path'`,
	).Scan(&startupPath, &startupSource))

	c := New()
	c.DSN = monitorDSN
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
	raw, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	ids := make(map[string]string, 2)
	for _, row := range functionRows(t, callTopQueries(t, c, "calls")) {
		query, _ := row["query"].(string)
		if row["user"] != app || (query != statement && query != qualified) {
			continue
		}
		id, _ := row["rowId"].(string)
		require.NotEmpty(t, id)
		ids[query] = base64.RawURLEncoding.EncodeToString([]byte(id))
	}
	require.Contains(t, ids, statement)
	require.Contains(t, ids, qualified)

	request := func(query string) funcapi.RawMethodRequest {
		return funcapi.RawMethodRequest{Method: "query-plan", Args: []string{"statement:" + ids[query]}}
	}
	checkPlan := func(t *testing.T, query, relation, path, source string, schemas ...string) {
		t.Helper()
		resp := raw.HandleRaw(ctx, request(query))
		rows := functionRows(t, resp)
		require.NotEmpty(t, rows)
		assert.Equal(t, relation, rows[0]["relation"])
		list, err := json.Marshal(schemas)
		require.NoError(t, err)
		assert.Contains(t, resp.Help, "search_path: "+path+".")
		assert.Contains(t, resp.Help, "Source: "+source+". Effective schemas: "+string(list)+".")
	}

	t.Run("shared startup fallback", func(t *testing.T) {
		sources := map[string]string{
			"default":            "server default",
			"configuration file": "server configuration file",
			"command line":       "server command line",
		}
		source := sources[startupSource]
		if source == "" || startupPath != `"$user", public` {
			t.Skip("this case needs a shared server search_path of `\"$user\", public`")
		}
		t.Logf("shared startup source: %s", source)
		checkPlan(t, statement, app+".readings", appIdent+", public", source, "pg_catalog", app, "public")
	})

	publicFirst := "public, " + app
	exec(t, "ALTER DATABASE "+dbIdent+" SET search_path = "+publicFirst)
	t.Run("database setting", func(t *testing.T) {
		checkPlan(t, statement, publicTable, publicFirst, "database", "pg_catalog", "public", app)
	})
	exec(t, "ALTER ROLE "+appIdent+" SET search_path = "+`"$user", public`)
	t.Run("role setting wins over database", func(t *testing.T) {
		checkPlan(t, statement, app+".readings", appIdent+", public", "role", "pg_catalog", app, "public")
	})
	roleInDB := "ALTER ROLE " + appIdent + " IN DATABASE " + dbIdent
	exec(t, roleInDB+" SET search_path = "+publicFirst)
	t.Run("role in database wins over role and database", func(t *testing.T) {
		checkPlan(t, statement, publicTable, publicFirst, "role in database", "pg_catalog", "public", app)
	})
	t.Run("explicit empty path still plans qualified reads", func(t *testing.T) {
		// FROM CURRENT preserves a zero-length setting in the catalog.
		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback() }()
		_, err = tx.ExecContext(ctx, `SELECT pg_catalog.set_config('search_path', '', true)`)
		require.NoError(t, err)
		_, err = tx.ExecContext(ctx, roleInDB+" SET search_path FROM CURRENT")
		require.NoError(t, err)
		require.NoError(t, tx.Commit())
		checkPlan(t, qualified, app+".readings", "(empty)", "role in database", "pg_catalog")
	})
	exec(t, roleInDB+" RESET search_path")
	exec(t, "ALTER ROLE "+appIdent+" RESET search_path")
	exec(t, "ALTER DATABASE "+dbIdent+" RESET search_path")

	t.Run("monitor-only path is refused before using the statement", func(t *testing.T) {
		exec(t, "ALTER ROLE "+monitorIdent+" SET search_path = public")
		deps := functionDeps{collector: c}
		dials, statementCalls := 0, 0
		router := pgfunc.NewRouter(queryPlanRoleTestDeps{
			functionDeps: deps,
			connect: func(ctx context.Context, database string) (pgfunc.PlanConn, error) {
				dials++
				conn, err := deps.ConnectDatabase(ctx, database)
				if err != nil {
					return nil, err
				}
				return queryPlanNoStatementConn{
					PlanConn: conn,
					relation: "readings",
					calls:    &statementCalls,
				}, nil
			},
		}, pgfunc.Config{Timeout: c.Timeout.Duration()})
		raw, ok := router.(funcapi.RawMethodHandler)
		require.True(t, ok)
		resp := raw.HandleRaw(ctx, request(statement))
		assert.Equal(t, 1, dials)
		assert.Zero(t, statementCalls, "the target refuses before using statement text")
		require.Equal(t, 400, resp.Status, resp.Message)
		assert.Nil(t, resp.Data)
		assert.Contains(t, resp.Message, "search_path")
	})
}
