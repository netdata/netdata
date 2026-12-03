// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NETDATA_POSTGRES_TEST_DSN names a role on a cluster with pg_stat_statements loaded and created in the DSN database.

func TestFunctionsDoNotWaitForMetricsPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t)

	// Hold the only metrics connection, as a slow metric query would.
	held, err := c.db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	for _, method := range functionMethods {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		params, err := c.funcRouter.MethodParams(ctx, method)
		require.NoError(t, err, method)
		response := c.funcRouter.Handle(ctx, method, funcapi.ResolveParams(params, nil))
		cancel()
		assert.Equal(t, 200, response.Status, "%s: %s", method, response.Message)
	}
}

func TestMetricsDoNotWaitForFunctionsPostgreSQL(t *testing.T) {
	c := newPoolTestCollector(t)

	// Hold the only Function connection, as a slow Function query would.
	held, err := c.functionDB.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = held.Close() }()

	assert.NoError(t, collectCycle(t, c))
}

func TestFunctionsShareTheOnlyConnectionPostgreSQL(t *testing.T) {
	c := newOneConnectionCollector(t, "")

	for range 2 {
		for _, method := range functionMethods {
			assert.Equal(t, 200, callFunction(t, c, method), method)
		}
		assert.NoError(t, collectCycle(t, c), "metrics keep working")
	}
	assert.Greater(t, c.functionsShareMetricsUntil.Load(), time.Now().UnixNano(), "Functions share after a refusal")
}

func TestMetricsKeepTheOnlyConnectionPostgreSQL(t *testing.T) {
	c := newOneConnectionCollector(t, "")
	admin := openTestDB(t, os.Getenv("NETDATA_POSTGRES_TEST_DSN"), "")

	// The metrics session closes, as when its lifetime ends.
	c.db.SetMaxIdleConns(0)
	c.db.SetMaxIdleConns(1)
	require.Zero(t, c.db.Stats().OpenConnections)

	status, err := overlapTopQueriesAndCollection(t, c, admin)
	assert.Equal(t, 200, status)
	assert.NoError(t, err, "metrics wait for the Function and collect")
	assert.Zero(t, c.functionDB.Stats().OpenConnections, "Functions keep no idle session")
}

func TestMetricsRefusedAtMostOncePerIntervalPostgreSQL(t *testing.T) {
	c := newOneConnectionCollector(t, "")
	ctx := context.Background()
	admin := openTestDB(t, os.Getenv("NETDATA_POSTGRES_TEST_DSN"), "")

	// Each round kills the metrics session, as a server restart or an idle session timeout does. The pool still
	// counts it, so a Function can open its own session and take the only slot while metrics reconnect.
	var failed int
	for round := range 3 {
		_, err := admin.ExecContext(ctx,
			`SELECT pg_terminate_backend(pid) FROM pg_catalog.pg_stat_activity WHERE usename = 'pgplans_one_conn'`)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return oneConnSessions(t, admin, "") == 0 },
			5*time.Second, 10*time.Millisecond, "round %d: sessions terminated", round)
		time.Sleep(1100 * time.Millisecond) // pgx checks a pooled session that was idle for more than a second

		status, err := overlapTopQueriesAndCollection(t, c, admin)
		assert.Equal(t, 200, status, "round %d", round)
		if err != nil {
			failed++
		}
		require.NoError(t, collectCycle(t, c), "round %d: metrics recover after the Function", round)
	}
	assert.LessOrEqual(t, failed, 1, "at most one overlapping collection fails per retry interval")
}

func TestRefusedDatabaseIsCollectedLaterPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	for _, stmt := range []string{
		`DROP DATABASE IF EXISTS pgplans_one_conn_db`,
		`CREATE DATABASE pgplans_one_conn_db`,
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	// The metrics session uses the only slot, so the server refuses the database's own pool.
	c := newOneConnectionCollector(t, "pgplans_one_conn_db")
	require.Contains(t, c.dbConns, "pgplans_one_conn_db")
	conn := c.dbConns["pgplans_one_conn_db"]
	retryAt := conn.retryAt
	require.True(t, retryAt.After(time.Now()), "a refused database is tried again later")
	for range 3 {
		require.NoError(t, collectCycle(t, c))
	}
	assert.Equal(t, retryAt, conn.retryAt, "not before the retry interval")
	assert.Zero(t, c.functionsShareMetricsUntil.Load(), "a per-database refusal does not make Functions share")

	_, err := admin.ExecContext(ctx, `ALTER ROLE pgplans_one_conn CONNECTION LIMIT 2`)
	require.NoError(t, err)
	conn.retryAt = time.Time{} // the retry interval passes
	require.NoError(t, collectCycle(t, c))
	assert.NotNil(t, conn.db, "a database refused for a connection limit is not given up")
}

func TestDatabaseLimitKeepsFunctionsOnTheirOwnConnectionPostgreSQL(t *testing.T) {
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name an isolated test cluster")
	}
	ctx := context.Background()
	admin := openTestDB(t, dsn, "")
	for _, stmt := range []string{
		`DROP DATABASE IF EXISTS pgplans_closed_db WITH (FORCE)`,
		`CREATE DATABASE pgplans_closed_db`,
		`ALTER DATABASE pgplans_closed_db CONNECTION LIMIT 0`, // as a DBA closes a database to new sessions
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	// A role without a connection limit: only the database refuses it.
	c := newRoleCollector(t, "pgplans_db_limit", -1, "pgplans_closed_db")
	require.Contains(t, c.dbConns, "pgplans_closed_db")
	assert.Nil(t, c.dbConns["pgplans_closed_db"].db)

	for _, method := range functionMethods {
		assert.Equal(t, 200, callFunction(t, c, method), method)
	}
	assert.Zero(t, c.functionsShareMetricsUntil.Load(), "another database's limit does not make Functions share")
}

// overlapTopQueriesAndCollection starts Top Queries, blocks it on a lock held on the statistics view, starts a metrics
// collection meanwhile, then releases the lock. It returns the Function status and the collection error.
func overlapTopQueriesAndCollection(t *testing.T, c *Collector, admin *sql.DB) (int, error) {
	t.Helper()
	ctx := context.Background()
	var view string
	require.NoError(t, admin.QueryRowContext(ctx, `
SELECT quote_ident(n.nspname) || '.pg_stat_statements'
FROM pg_catalog.pg_extension e JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
WHERE e.extname = 'pg_stat_statements'`).Scan(&view))
	lock, err := admin.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = lock.Rollback() }()
	_, err = lock.ExecContext(ctx, "LOCK TABLE "+view+" IN ACCESS EXCLUSIVE MODE")
	require.NoError(t, err)

	functionStatus := make(chan int, 1)
	go func() {
		ctx, cancel := funcapi.WithMethodTimeout(ctx, c.funcRouter, "top-queries")
		defer cancel()
		params, err := c.funcRouter.MethodParams(ctx, "top-queries")
		if err != nil {
			functionStatus <- 0
			return
		}
		params = funcapi.MergeParamConfigs(methodRequiredParams("top-queries"), params)
		functionStatus <- c.funcRouter.Handle(ctx, "top-queries", funcapi.ResolveParams(params, nil)).Status
	}()
	require.Eventually(t, func() bool { return oneConnSessions(t, admin, "Lock") == 1 },
		5*time.Second, 10*time.Millisecond, "the Function waits for the lock")

	// Metrics collection starts meanwhile: it waits for the session, or fails at once when it cannot get one.
	waits := c.db.Stats().WaitCount
	collected := make(chan error, 1)
	cc := mustCycleController(t, c.MetricStore())
	go func() {
		// A store cycle as the job runtime runs it, without require: it must not fail the test from a goroutine.
		cc.BeginCycle()
		if err := c.Collect(ctx); err != nil {
			cc.AbortCycle()
			collected <- err
			return
		}
		collected <- cc.CommitCycleSuccess()
	}()
	require.Eventually(t, func() bool { return c.db.Stats().WaitCount > waits || len(collected) > 0 },
		5*time.Second, 10*time.Millisecond)
	require.NoError(t, lock.Rollback())

	return <-functionStatus, <-collected
}

// oneConnSessions counts the sessions of the one-connection role, only those waiting on waitEventType when it is set.
func oneConnSessions(t *testing.T, admin *sql.DB, waitEventType string) int {
	t.Helper()
	var n int
	err := admin.QueryRowContext(context.Background(), `
SELECT count(*) FROM pg_catalog.pg_stat_activity
WHERE usename = 'pgplans_one_conn' AND ($1 = '' OR wait_event_type = $1)`, waitEventType).Scan(&n)
	if err != nil {
		return -1
	}
	return n
}

// newOneConnectionCollector returns a collector that has collected once as a role allowed one connection, with
// dbSelector as collect_databases_matching.
func newOneConnectionCollector(t *testing.T, dbSelector string) *Collector {
	t.Helper()
	return newRoleCollector(t, "pgplans_one_conn", 1, dbSelector)
}

// newRoleCollector returns a collector that has collected once as a new pg_monitor role with the given connection
// limit (-1 for none), with dbSelector as collect_databases_matching.
func newRoleCollector(t *testing.T, role string, connLimit int, dbSelector string) *Collector {
	t.Helper()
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
		fmt.Sprintf(`DROP ROLE IF EXISTS %s`, role),
		fmt.Sprintf(`CREATE ROLE %s LOGIN CONNECTION LIMIT %d PASSWORD '%s'`, role, connLimit, password),
		fmt.Sprintf(`GRANT pg_monitor TO %s`, role),
	} {
		_, err := admin.ExecContext(ctx, stmt)
		require.NoError(t, err, "role setup")
	}
	// A DSN, not a registered connection config: the collector parses it again for each database it connects to.
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	require.Contains(t, []string{"postgres", "postgresql"}, u.Scheme, "NETDATA_POSTGRES_TEST_DSN must be a URL")
	u.User = url.UserPassword(role, password)

	c := New()
	c.DSN = u.String()
	c.DBSelector = dbSelector
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(ctx) })
	require.NoError(t, collectCycle(t, c))
	return c
}

// callFunction calls a Function in the controller's order and returns the response status.
func callFunction(t *testing.T, c *Collector, method string) int {
	t.Helper()
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, method)
	defer cancel()
	params, err := c.funcRouter.MethodParams(ctx, method)
	require.NoError(t, err, method)
	params = funcapi.MergeParamConfigs(methodRequiredParams(method), params)
	response := c.funcRouter.Handle(ctx, method, funcapi.ResolveParams(params, nil))
	if response.Status != 200 {
		t.Logf("%s: %s", method, response.Message)
	}
	return response.Status
}

func methodRequiredParams(method string) []funcapi.ParamConfig {
	for _, m := range pgfunc.Methods() {
		if m.ID == method {
			return m.RequiredParams
		}
	}
	return nil
}

func newPoolTestCollector(t *testing.T) *Collector {
	t.Helper()
	dsn := os.Getenv("NETDATA_POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("NETDATA_POSTGRES_TEST_DSN must name a test cluster")
	}
	c := New()
	c.DSN = dsn
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, collectCycle(t, c))
	return c
}
