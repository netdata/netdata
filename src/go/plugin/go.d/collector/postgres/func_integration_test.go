// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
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
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run against isolated clusters: they create roles, databases and schemas, and reset statistics.
// NETDATA_POSTGRES_TEST_DSN names a superuser on a cluster with pg_stat_statements loaded and created in the DSN
// database; NETDATA_POSTGRES_PGSM_TEST_DSN names a superuser on a cluster with pg_stat_monitor loaded and created.
// The co-installation case also needs pg_stat_statements preloaded on the pg_stat_monitor cluster.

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

	dsn = queryPlanTestRoleDSN(t, dsn, "", role, password)
	db := openTestDB(t, dsn, "")
	table := schema + ".readings"
	view := schema + ".locked_readings"
	domain := schema + ".required_reading"
	partitioned := schema + ".partitioned_readings"
	for _, stmt := range []string{
		"CREATE TABLE " + table + " (update integer)",
		"INSERT INTO " + table + " VALUES (4)",
		"CREATE VIEW " + view + " AS SELECT update FROM " + table + " FOR SHARE",
		"CREATE DOMAIN " + domain + " AS integer NOT NULL",
		"CREATE TABLE " + partitioned + " (value integer) PARTITION BY RANGE (value)",
		"CREATE TABLE " + schema + ".lower_readings PARTITION OF " + partitioned + " FOR VALUES FROM (0) TO (10)",
		"CREATE TABLE " + schema + ".upper_readings PARTITION OF " + partitioned + " FOR VALUES FROM (10) TO (20)",
		"INSERT INTO " + partitioned + " VALUES (4), (14)",
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	longPrefix := "SELECT update\n  /* source layout "
	longRead := longPrefix + strings.Repeat("é", 5_000) + " */\nFROM " + table + " LIMIT 1"
	for _, stmt := range []string{longRead, "SELECT update FROM " + view, "SELECT 4::" + domain} {
		var value int
		require.NoError(t, db.QueryRowContext(ctx, stmt).Scan(&value))
		require.Equal(t, 4, value)
	}
	partitionRead := "SELECT value FROM " + partitioned + " WHERE value = $1"
	var value int
	require.NoError(t, db.QueryRowContext(ctx, partitionRead, 4).Scan(&value))
	require.Equal(t, 4, value)

	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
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
		require.Len(t, rows, 2)
		assert.Equal(t, "Limit", rows[0]["nodeType"])
		assert.Equal(t, role+".readings", rows[1]["relation"], "the table and LIMIT are beyond the selector preview")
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
	t.Run("partition bound parameter", func(t *testing.T) {
		resp := explain(findOption(t, partitionRead).ID)
		if version < 160000 {
			assert.Equal(t, 400, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, "omitted partition scans")
			assert.Nil(t, resp.Data)
			return
		}
		var scanned []string
		for _, row := range functionRows(t, resp) {
			if relation, ok := row["relation"].(string); ok && relation != "" {
				scanned = append(scanned, relation)
			}
		}
		assert.ElementsMatch(t, []string{role + ".lower_readings", role + ".upper_readings"}, scanned)
	})
}

func TestQueryPlanStatisticsViewPostgreSQL(t *testing.T) {
	for name, tc := range map[string]struct {
		provider string
		env      string
		version  string
	}{
		"pg_stat_statements": {
			provider: "pg_stat_statements",
			env:      "NETDATA_POSTGRES_TEST_DSN",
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
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skip(tc.env + " must name an isolated test cluster")
			}
			testQueryPlanStatisticsView(t, dsn, tc.provider, tc.version)
		})
	}
}

func testQueryPlanStatisticsView(t *testing.T, dsn, provider, apiVersion string) {
	t.Helper()
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	var version int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT current_setting('server_version_num')::int`).Scan(&version))
	if version < 120000 {
		t.Skip("Query Plan requires PostgreSQL 12 or later")
	}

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
	ident := pgx.Identifier{name}.Sanitize()
	password := rand.Text()
	_, err := admin.ExecContext(ctx, fmt.Sprintf("CREATE ROLE %s LOGIN PASSWORD '%s'", ident, password))
	require.NoError(t, err, "create the test role")
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP ROLE "+ident)
		assert.NoError(t, err)
	})
	_, err = admin.ExecContext(ctx, "CREATE DATABASE "+ident)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP DATABASE "+ident)
		assert.NoError(t, err)
	})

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
		require.Len(t, resp.RequiredParams, 1)
		var selected string
		for _, option := range resp.RequiredParams[0].Options {
			if option.Name == name+" · "+role+" · "+text {
				assert.False(t, option.Disabled, option.Name)
				selected = option.ID
				break
			}
		}
		require.Equal(t, base64.RawURLEncoding.EncodeToString([]byte(id)), selected,
			"Query Plan and Top Queries name the same statement")
		resp = raw.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Args: []string{"statement:" + selected}})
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

func TestQueryPlanTargetRolesPostgreSQL(t *testing.T) {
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

	exec := func(t *testing.T, stmt string) {
		t.Helper()
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	suffix := strings.ToLower(rand.Text())
	login := "qp_login_" + suffix
	app := "qp_app_" + suffix
	reduced := "qp_reduced_" + suffix
	password := rand.Text()
	for _, name := range []string{login, app, reduced} {
		ident := pgx.Identifier{name}.Sanitize()
		// The password is generated by rand.Text and consists only of base32 characters.
		_, err := admin.ExecContext(ctx, "CREATE ROLE "+ident+" LOGIN PASSWORD '"+password+"'")
		require.NoError(t, err, "create the test role")
		t.Cleanup(func() {
			_, err := admin.ExecContext(ctx, "DROP ROLE "+ident)
			assert.NoError(t, err)
		})
	}
	loginIdent := pgx.Identifier{login}.Sanitize()
	appIdent := pgx.Identifier{app}.Sanitize()
	reducedIdent := pgx.Identifier{reduced}.Sanitize()
	schema := "qp_roles_" + suffix
	schemaIdent := pgx.Identifier{schema}.Sanitize()
	relation := schema + ".readings"
	exec(t, "CREATE SCHEMA "+schemaIdent)
	t.Cleanup(func() {
		_, err := admin.ExecContext(ctx, "DROP SCHEMA "+schemaIdent+" CASCADE")
		assert.NoError(t, err)
	})
	for _, stmt := range []string{
		"GRANT pg_read_all_stats TO " + loginIdent,
		"GRANT " + reducedIdent + " TO " + loginIdent,
		"CREATE TABLE " + relation + " (value integer)",
		"INSERT INTO " + relation + " VALUES (7)",
		"GRANT USAGE ON SCHEMA " + schemaIdent + " TO " + strings.Join([]string{loginIdent, appIdent, reducedIdent}, ", "),
		"GRANT SELECT ON " + relation + " TO " + strings.Join([]string{loginIdent, appIdent, reducedIdent}, ", "),
		"ALTER ROLE " + appIdent + " SET search_path = public",
	} {
		exec(t, stmt)
	}
	appDB := openTestDB(t, queryPlanTestRoleDSN(t, dsn, "", app, password), "")
	statement := "SELECT value FROM " + relation
	var value int
	require.NoError(t, appDB.QueryRowContext(ctx, statement).Scan(&value))
	require.Equal(t, 7, value)

	loginDSN := queryPlanTestRoleDSN(t, dsn, "", login, password)
	c := New()
	c.DSN = loginDSN
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, c.Check(ctx))
	var id string
	for _, row := range functionRows(t, callTopQueries(t, c, "calls")) {
		if row["user"] == app && row["query"] == statement {
			id, _ = row["rowId"].(string)
			break
		}
	}
	require.NotEmpty(t, id, "the test statement has a real Top Queries Row ID")
	id = base64.RawURLEncoding.EncodeToString([]byte(id))

	grant := "GRANT " + loginIdent + " TO " + appIdent
	revoke := "REVOKE " + loginIdent + " FROM " + appIdent
	assumptionOnly := grant
	if version < 160000 {
		exec(t, "ALTER ROLE "+appIdent+" NOINHERIT")
	} else {
		assumptionOnly += " WITH INHERIT FALSE, SET TRUE"
	}

	type roleScenario struct {
		name          string
		beforeListing string
		beforeConnect string
		targetSetup   string
		privileged    bool
		preview       bool
		planAll       bool
		status        int
	}
	scenarios := []roleScenario{
		{
			name:          "assumption without inheritance",
			beforeListing: assumptionOnly,
			preview:       true,
			status:        200,
		},
		{
			name:          "grant after listing",
			beforeConnect: assumptionOnly,
			status:        200,
		},
		{
			name:          "revoke after listing",
			beforeListing: assumptionOnly,
			beforeConnect: revoke,
			preview:       true,
			status:        400,
		},
		{
			name:          "switched monitoring role",
			beforeListing: assumptionOnly,
			targetSetup:   "SET ROLE " + reducedIdent,
			preview:       true,
			status:        400,
		},
		{
			name:    "safe widening",
			preview: true,
			planAll: true,
			status:  200,
		},
		{
			name:        "privileged login under reduced session authorization",
			targetSetup: "SET SESSION AUTHORIZATION " + reducedIdent,
			privileged:  true,
			preview:     false,
			planAll:     true,
			status:      503,
		},
	}
	if version >= 160000 {
		scenarios = append(scenarios, roleScenario{
			name:          "inheritance without assumption",
			beforeListing: grant + " WITH INHERIT TRUE, SET FALSE",
			status:        400,
		})
	}

	for _, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			if tc.beforeListing != "" {
				exec(t, tc.beforeListing)
			}
			if tc.beforeListing != "" || tc.beforeConnect != "" {
				t.Cleanup(func() { exec(t, revoke) })
			}
			collector := c
			if tc.privileged {
				collector = New()
				collector.DSN = dsn
				require.NoError(t, collector.Init(ctx))
				t.Cleanup(func() { collector.Cleanup(ctx) })
				require.NoError(t, collector.Check(ctx))
			}
			deps := functionDeps{collector: collector}
			dials, statementCalls := 0, 0
			router := pgfunc.NewRouter(queryPlanRoleTestDeps{
				functionDeps: deps,
				connect: func(ctx context.Context, database string) (pgfunc.PlanConn, error) {
					dials++
					if tc.beforeConnect != "" {
						if _, err := admin.ExecContext(ctx, tc.beforeConnect); err != nil {
							return nil, err
						}
					}
					conn, err := deps.ConnectDatabase(ctx, database)
					if err != nil {
						return nil, err
					}
					if tc.targetSetup != "" {
						_, err := conn.SimpleQuery(ctx, tc.targetSetup)
						if err != nil {
							_ = conn.Close(ctx)
							return nil, err
						}
					}
					if tc.status != 200 {
						conn = queryPlanNoStatementConn{
							PlanConn: conn,
							relation: relation,
							calls:    &statementCalls,
						}
					}
					return conn, nil
				},
			}, pgfunc.Config{
				Functions: pgfunc.FunctionsConfig{
					QueryPlan: pgfunc.QueryPlanConfig{PlanAllStatements: tc.planAll},
				},
				Timeout: collector.Timeout.Duration(),
			})
			raw, ok := router.(funcapi.RawMethodHandler)
			require.True(t, ok)
			info := raw.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
			require.Equal(t, 200, info.Status, info.Message)
			require.Len(t, info.RequiredParams, 1)
			var selected *funcapi.ParamOption
			for i := range info.RequiredParams[0].Options {
				option := &info.RequiredParams[0].Options[i]
				if option.ID == id {
					selected = option
					break
				}
			}
			require.NotNil(t, selected, "the recorded statement is in the selector")
			require.Equal(t, !tc.preview, selected.Disabled, selected.Name)
			require.Zero(t, dials, "preview never connects to the target")
			resp := raw.HandleRaw(
				ctx,
				funcapi.RawMethodRequest{Method: "query-plan", Args: []string{"statement:" + id}},
			)
			assert.Equal(t, 1, dials, "the explicit selection is checked on the target")
			assert.Zero(t, statementCalls, "the target refusal precedes all statement-derived protocol calls")
			require.Equal(t, tc.status, resp.Status, resp.Message)
			switch tc.status {
			case 200:
				rows := functionRows(t, resp)
				require.NotEmpty(t, rows)
				assert.Equal(t, relation, rows[0]["relation"])
			case 400:
				if tc.targetSetup != "" {
					assert.Contains(
						t,
						resp.Message,
						"default planning requires the monitoring login, session role and effective role to match",
					)
				} else {
					assert.Contains(t, resp.Message, "cannot assume the monitoring role")
				}
				assert.Nil(t, resp.Data)
			case 503:
				assert.Contains(t, resp.Message, "plan_all_statements")
				assert.Contains(t, resp.Message, "non-superuser")
				assert.Nil(t, resp.Data)
			}
		})
	}
}

type queryPlanRoleTestDeps struct {
	functionDeps
	connect func(context.Context, string) (pgfunc.PlanConn, error)
}

func (d queryPlanRoleTestDeps) ConnectDatabase(ctx context.Context, database string) (pgfunc.PlanConn, error) {
	return d.connect(ctx, database)
}

// Refusal cases keep the real target connection for the role decision and stop any unexpected statement text
// before it reaches PostgreSQL.
type queryPlanNoStatementConn struct {
	pgfunc.PlanConn
	relation string
	calls    *int
}

func (c queryPlanNoStatementConn) SimpleQuery(ctx context.Context, sql string) ([]string, error) {
	if err := c.check(sql); err != nil {
		return nil, err
	}
	return c.PlanConn.SimpleQuery(ctx, sql)
}

func (c queryPlanNoStatementConn) Query(ctx context.Context, sql string, args ...string) ([]string, error) {
	if err := c.check(sql, args...); err != nil {
		return nil, err
	}
	return c.PlanConn.Query(ctx, sql, args...)
}

func (c queryPlanNoStatementConn) QueryRow(ctx context.Context, sql string, args ...string) ([]string, error) {
	if err := c.check(sql, args...); err != nil {
		return nil, err
	}
	return c.PlanConn.QueryRow(ctx, sql, args...)
}

func (c queryPlanNoStatementConn) Parse(context.Context, string) error {
	return c.unexpectedStatement()
}

func (c queryPlanNoStatementConn) check(sql string, args ...string) error {
	if strings.Contains(sql, c.relation) || strings.HasPrefix(sql, "PREPARE ") || strings.HasPrefix(sql, "EXPLAIN ") {
		return c.unexpectedStatement()
	}
	for _, arg := range args {
		if strings.Contains(arg, c.relation) {
			return c.unexpectedStatement()
		}
	}
	return nil
}

func (c queryPlanNoStatementConn) unexpectedStatement() error {
	(*c.calls)++
	return errors.New("statement reached a target connection that should refuse it")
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
