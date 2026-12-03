// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run against isolated clusters: they create roles, databases and schemas, and reset statistics.
// NETDATA_POSTGRES_TEST_DSN names a superuser on a cluster with pg_stat_statements loaded and created in the DSN
// database; NETDATA_POSTGRES_PGSM_TEST_DSN names a superuser on a cluster with pg_stat_monitor loaded and created.

func TestTopQueriesRowIdentityPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	for _, stmt := range []string{
		`DROP DATABASE IF EXISTS pgplans_db1 WITH (FORCE)`,
		`DROP DATABASE IF EXISTS pgplans_db2 WITH (FORCE)`,
		`DROP ROLE IF EXISTS pgplans_login1`,
		`DROP ROLE IF EXISTS pgplans_login2`,
		`DROP ROLE IF EXISTS pgplans_nologin`,
		`CREATE DATABASE pgplans_db1`,
		`CREATE DATABASE pgplans_db2`,
		`CREATE ROLE pgplans_login1 LOGIN`,
		`CREATE ROLE pgplans_login2 LOGIN`,
		`CREATE ROLE pgplans_nologin NOLOGIN`,
		`SELECT pg_stat_statements_reset()`,
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	// The same statement in two databases under two login roles, plus a NOLOGIN role reached through SET ROLE.
	runs := map[string][]string{
		"pgplans_db1": {"pgplans_login1", "pgplans_login2", "pgplans_nologin"},
		"pgplans_db2": {"pgplans_login1", "pgplans_login2"},
	}
	want := make(map[string]bool)
	for dbname, roles := range runs {
		db := openTestDB(t, dsn, dbname)
		for _, role := range roles {
			conn, err := db.Conn(ctx)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, "SET ROLE "+role)
			require.NoError(t, err)
			_, err = conn.ExecContext(ctx, `SELECT 4242 AS pgplans_identity_marker`)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
			want[dbname+"/"+role] = true
		}
	}

	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, collectCycle(t, c))

	resp := callTopQueries(t, c, "calls")
	rows := functionRows(t, resp)
	assertUniqueKeys(t, resp, rows)

	got := make(map[string]bool)
	for _, row := range rows {
		if strings.Contains(fmt.Sprint(row["query"]), "pgplans_identity_marker") {
			got[fmt.Sprintf("%v/%v", row["database"], row["user"])] = true
		}
	}
	assert.Equal(t, want, got, "one row per database and role, including the NOLOGIN role")
	assert.Contains(t, resp.Columns, "blkReadTime")
	assert.Contains(t, resp.Columns, "blkWriteTime")
}

func TestTopQueriesUnprivilegedPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	secret := make([]byte, 16)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	password := hex.EncodeToString(secret)

	admin := openTestDB(t, dsn, "")
	for _, stmt := range []string{
		`DROP ROLE IF EXISTS pgplans_monitor`,
		`DROP ROLE IF EXISTS pgplans_other`,
		fmt.Sprintf(`CREATE ROLE pgplans_monitor LOGIN PASSWORD '%s'`, password),
		`CREATE ROLE pgplans_other NOLOGIN`,
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, "role setup")
	}
	// Statements of another role, which pgplans_monitor sees without query text and queryid.
	conn, err := admin.Conn(ctx)
	require.NoError(t, err)
	for _, stmt := range []string{`SET ROLE pgplans_other`, `SELECT 1 AS pgplans_hidden_a`, `SELECT 2, 3 AS pgplans_hidden_b`} {
		_, err := conn.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	require.NoError(t, conn.Close())

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.User, cfg.Password = "pgplans_monitor", password
	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })

	c := New()
	c.DSN = connStr
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })

	resp := callTopQueries(t, c, "calls")
	rows := functionRows(t, resp)
	assertUniqueKeys(t, resp, rows)

	var hidden int
	for _, row := range rows {
		if row["user"] == "pgplans_other" {
			hidden++
			assert.Empty(t, row["queryid"], "another role's queryid is hidden")
		}
	}
	assert.Positive(t, hidden, "rows of another role are listed, merged per database, user and toplevel")
}

func TestTopQueriesFirstParamsFollowTheViewPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t) // a new job: no Top Queries request has detected the view yet
	admin := openTestDB(t, os.Getenv("NETDATA_POSTGRES_TEST_DSN"), "")
	var monitor bool
	require.NoError(t, admin.QueryRowContext(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_extension WHERE extname = 'pg_stat_monitor')`).Scan(&monitor))
	if monitor {
		t.Skip("the DSN database has pg_stat_monitor, which has CPU time columns")
	}

	// The first scoped info request asks for the parameters, as a data request validates against them.
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, "top-queries")
	defer cancel()
	params, err := c.funcRouter.MethodParams(ctx, "top-queries")
	require.NoError(t, err)

	var sorts []string
	for _, param := range params {
		if param.ID == "__sort" {
			for _, option := range param.Options {
				sorts = append(sorts, option.ID)
			}
		}
	}
	assert.Contains(t, sorts, "totalTime")
	assert.NotContains(t, sorts, "cpuUserTime", "pg_stat_statements has no CPU time columns")
}

func TestTopQueriesExtensionSchemaPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	for _, stmt := range []string{
		`DROP DATABASE IF EXISTS pgplans_extschema WITH (FORCE)`,
		`CREATE DATABASE pgplans_extschema`,
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	db := openTestDB(t, dsn, "pgplans_extschema")
	for _, stmt := range []string{
		`CREATE SCHEMA extensions`,
		`CREATE EXTENSION pg_stat_statements SCHEMA extensions`,
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.Database = "pgplans_extschema"
	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })

	c := New()
	c.DSN = connStr
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, collectCycle(t, c))

	resp := callTopQueries(t, c, "totalTime")
	rows := functionRows(t, resp)
	assert.NotEmpty(t, rows)
	assertUniqueKeys(t, resp, rows)
}

func TestTopQueriesExtensionUpdatePostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	var available int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_available_extension_versions
WHERE name = 'pg_stat_statements' AND version IN ('1.10', '1.11')`).Scan(&available))
	if available != 2 {
		t.Skip("needs pg_stat_statements 1.10 and 1.11 (PostgreSQL 17+)")
	}
	for _, stmt := range []string{
		`DROP DATABASE IF EXISTS pgplans_extupdate WITH (FORCE)`,
		`CREATE DATABASE pgplans_extupdate`,
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	db := openTestDB(t, dsn, "pgplans_extupdate")
	_, err := db.ExecContext(ctx, `CREATE EXTENSION pg_stat_statements VERSION '1.10'`)
	require.NoError(t, err)

	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	cfg.Database = "pgplans_extupdate"
	connStr := stdlib.RegisterConnConfig(cfg)
	t.Cleanup(func() { stdlib.UnregisterConnConfig(connStr) })

	c := New()
	c.DSN = connStr
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, collectCycle(t, c))
	assert.NotEmpty(t, functionRows(t, callTopQueries(t, c, "totalTime")))

	// 1.11 renames blk_read_time and blk_write_time to shared_blk_read_time and shared_blk_write_time.
	_, err = db.ExecContext(ctx, `ALTER EXTENSION pg_stat_statements UPDATE TO '1.11'`)
	require.NoError(t, err)

	resp := callTopQueries(t, c, "totalTime")
	assert.Equal(t, 500, resp.Status, "the first call after the update uses the detected columns")
	assert.Contains(t, resp.Message, "does not exist")

	resp = callTopQueries(t, c, "totalTime")
	rows := functionRows(t, resp)
	assert.NotEmpty(t, rows)
	assert.Contains(t, resp.Columns, "blkReadTime")
}

func TestQueryPlanStatementSelectionPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated pg_stat_statements test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	var database string
	var version int
	require.NoError(t, admin.QueryRowContext(ctx,
		`SELECT current_database(), current_setting('server_version_num')::int`).Scan(&database, &version))
	if version < 120000 {
		t.Skip("Query Plan requires PostgreSQL 12 or later")
	}

	role := "qp_review_" + strings.ToLower(rand.Text())
	schema := pgx.Identifier{role}.Sanitize()
	password := rand.Text()
	_, err := admin.ExecContext(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", schema, password))
	require.NoError(t, err, "create the test role")
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP ROLE "+schema)
		assert.NoError(t, err)
	})
	_, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema+" AUTHORIZATION "+schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		assert.NoError(t, err)
	})

	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		require.NoError(t, err)
		u.User = url.UserPassword(role, password)
		query := u.Query()
		query.Del("user")
		query.Del("password")
		u.RawQuery = query.Encode()
		dsn = u.String()
	} else {
		// The generated role and password consist solely of identifier-safe characters.
		dsn += " user=" + role + " password=" + password
	}
	db := openTestDB(t, dsn, "")
	table := schema + ".readings"
	view := schema + ".locked_readings"
	domain := schema + ".required_reading"
	for _, stmt := range []string{
		"CREATE TABLE " + table + " (update integer)",
		"INSERT INTO " + table + " VALUES (4)",
		"CREATE VIEW " + view + " AS SELECT update FROM " + table + " FOR SHARE",
		"CREATE DOMAIN " + domain + " AS integer NOT NULL",
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	longPrefix := "SELECT update\n  /* source layout "
	longRead := longPrefix + strings.Repeat("x", 5_000) + " */\nFROM " + table
	for _, stmt := range []string{longRead, "SELECT update FROM " + view, "SELECT 4::" + domain} {
		var value int
		require.NoError(t, db.QueryRowContext(ctx, stmt).Scan(&value))
		require.Equal(t, 4, value)
	}

	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	info := router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
	require.Equal(t, 200, info.Status, info.Message)
	require.Len(t, info.RequiredParams, 1)
	require.Equal(t, "statement", info.RequiredParams[0].ID)
	findOption := func(t *testing.T, name string) funcapi.ParamOption {
		t.Helper()
		for _, option := range info.RequiredParams[0].Options {
			if strings.Contains(option.Name, name) {
				require.False(t, option.Disabled, option.Name)
				require.NotEmpty(t, option.ID)
				return option
			}
		}
		t.Fatalf("no statement option matching %q", name)
		return funcapi.ParamOption{}
	}
	explain := func(id string) *funcapi.FunctionResponse {
		return router.HandleRaw(ctx, funcapi.RawMethodRequest{
			Method: "query-plan", Args: []string{"statement:" + id},
		})
	}

	t.Run("long read by selector ID", func(t *testing.T) {
		prefix := database + " · " + role + " · SELECT · "
		option := findOption(t, prefix)
		rowID, err := base64.RawURLEncoding.DecodeString(option.ID)
		require.NoError(t, err)
		assert.Equal(t, prefix+string(rowID)+" (full text checked on selection)", option.Name)
		resp := explain(option.ID)
		rows := functionRows(t, resp)
		require.NotEmpty(t, rows)
		assert.Equal(t, role+".readings", rows[0]["relation"], "the table is beyond the selector preview")
		assert.Contains(t, resp.Help, "Statement: "+longPrefix)
	})
	t.Run("view with rewritten row locking", func(t *testing.T) {
		resp := explain(findOption(t, "SELECT update FROM "+view).ID)
		assert.Equal(t, 400, resp.Status, resp.Message)
		assert.Contains(t, resp.Message, "locks rows")
		assert.Nil(t, resp.Data)
	})
	t.Run("domain parameter", func(t *testing.T) {
		resp := explain(findOption(t, "SELECT $1::"+domain).ID)
		if version < 160000 {
			assert.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "NULL parameter values")
			assert.Nil(t, resp.Data)
			return
		}
		assert.NotEmpty(t, functionRows(t, resp))
	})
}

func TestTopQueriesPgStatMonitorAggregation(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_PGSM_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_PGSM_TEST_DSN must name an isolated pg_stat_monitor test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	var bucketSeconds int
	require.NoError(t, admin.QueryRowContext(ctx,
		`SELECT setting::int FROM pg_settings WHERE name = 'pg_stat_monitor.pgsm_bucket_time'`).Scan(&bucketSeconds))
	require.LessOrEqual(t, bucketSeconds, 2, "the test needs short buckets (pg_stat_monitor.pgsm_bucket_time)")
	_, err := admin.ExecContext(ctx, `SELECT pg_stat_monitor_reset()`)
	require.NoError(t, err)

	const executions = 5
	conn, err := admin.Conn(ctx)
	require.NoError(t, err)
	for i := range executions {
		if i > 0 {
			time.Sleep(time.Duration(bucketSeconds)*time.Second + 100*time.Millisecond)
		}
		_, err := conn.ExecContext(ctx, `SELECT pg_sleep(0.01 * (1 + random())), 4242 AS pgplans_pgsm_marker`)
		require.NoError(t, err)
	}
	require.NoError(t, conn.Close())

	var buckets, rawCalls int64
	var rawTotal, rawSumSquares float64
	require.NoError(t, admin.QueryRowContext(ctx, `
SELECT count(DISTINCT bucket), sum(calls), sum(total_exec_time),
       sum(calls * (stddev_exec_time ^ 2) + total_exec_time ^ 2 / calls)
FROM pg_stat_monitor
WHERE query LIKE '%pgplans_pgsm_marker%' AND query NOT LIKE '%pg_stat_monitor%' AND calls > 0`).
		Scan(&buckets, &rawCalls, &rawTotal, &rawSumSquares))
	require.Greater(t, buckets, int64(1), "the marker must span several buckets")
	require.EqualValues(t, executions, rawCalls)

	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, collectCycle(t, c))

	resp := callTopQueries(t, c, "calls")
	rows := functionRows(t, resp)
	assertUniqueKeys(t, resp, rows)

	var markers []map[string]any
	for _, row := range rows {
		q := fmt.Sprint(row["query"])
		if strings.Contains(q, "pgplans_pgsm_marker") && !strings.Contains(q, "pg_stat_monitor") {
			markers = append(markers, row)
		}
	}
	require.Len(t, markers, 1, "one row per statement identity, not one per bucket")
	row := markers[0]
	assert.EqualValues(t, executions, row["calls"])
	assert.InDelta(t, rawTotal, row["totalTime"], 1e-6)
	mean := rawTotal / float64(rawCalls)
	assert.InDelta(t, mean, row["meanTime"], 1e-6)
	if v, ok := row["stddevTime"]; ok {
		wantStddev := math.Sqrt(math.Max(rawSumSquares/float64(rawCalls)-mean*mean, 0))
		assert.InDelta(t, wantStddev, v, 1e-6)
	}
}

func callTopQueries(t *testing.T, c *Collector, sort string) *funcapi.FunctionResponse {
	t.Helper()
	// As the Functions controller: one deadline for the request, and the returned params merged into the declared ones.
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, "top-queries")
	defer cancel()
	params, err := c.funcRouter.MethodParams(ctx, "top-queries")
	require.NoError(t, err)
	params = funcapi.MergeParamConfigs(methodRequiredParams("top-queries"), params)
	return c.funcRouter.Handle(ctx, "top-queries", funcapi.ResolveParams(params, map[string][]string{"__sort": {sort}}))
}

func functionRows(t *testing.T, resp *funcapi.FunctionResponse) []map[string]any {
	t.Helper()
	require.Equal(t, 200, resp.Status, resp.Message)
	index := make(map[string]int, len(resp.Columns))
	for name, col := range resp.Columns {
		index[name] = col.(map[string]any)["index"].(int)
	}
	data, ok := resp.Data.([][]any)
	require.True(t, ok, "unexpected data type %T", resp.Data)
	rows := make([]map[string]any, 0, len(data))
	for _, values := range data {
		row := make(map[string]any, len(index))
		for name, i := range index {
			row[name] = values[i]
		}
		rows = append(rows, row)
	}
	return rows
}

func assertUniqueKeys(t *testing.T, resp *funcapi.FunctionResponse, rows []map[string]any) {
	t.Helper()
	var keyColumn string
	for name, col := range resp.Columns {
		if col.(map[string]any)["unique_key"] == true {
			require.Empty(t, keyColumn, "more than one unique_key column")
			keyColumn = name
		}
	}
	require.NotEmpty(t, keyColumn, "no unique_key column")
	seen := make(map[string]int, len(rows))
	for _, row := range rows {
		key := fmt.Sprint(row[keyColumn])
		require.NotNil(t, row[keyColumn], "NULL %s in row %v", keyColumn, row)
		seen[key]++
	}
	for key, n := range seen {
		assert.Equal(t, 1, n, "%s %q repeats", keyColumn, key)
	}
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
