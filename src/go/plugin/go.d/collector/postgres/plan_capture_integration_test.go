// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// Run with NETDATA_POSTGRES_TEST_DSN, and NETDATA_POSTGRES_PGSM_TEST_DSN for pg_stat_monitor, naming isolated clusters
// that preload pg_stat_statements (and pg_stat_monitor). The test creates and drops its own role and database, whose
// encoding must be declared (not SQL_ASCII).
func TestPlanCapturePostgreSQL(t *testing.T) {
	for provider, env := range map[string]string{
		"pg_stat_statements": queryPlanTestDSNEnv,
		"pg_stat_monitor":    "NETDATA_POSTGRES_PGSM_TEST_DSN",
	} {
		t.Run(provider, func(t *testing.T) {
			testPlanCapture(t, openQueryPlanTestCluster(t, env), provider)
		})
	}
}

// testPlanCapture charts a statement through real collections, captures its plan after the ranking, and captures it
// again after its index is dropped: the second round records the change.
func testPlanCapture(t *testing.T, cluster queryPlanTestCluster, provider string) {
	t.Helper()
	ctx := t.Context()
	var preloaded bool
	require.NoError(t, cluster.admin.QueryRowContext(ctx,
		`SELECT current_setting('pg_stat_statements.max', true) IS NOT NULL`).Scan(&preloaded))
	if !preloaded {
		t.Skip("charted statements need pg_stat_statements preloaded")
	}
	source := pgfunc.PlanSourceGeneric
	if provider == "pg_stat_monitor" {
		var plans sql.NullString
		require.NoError(t, cluster.admin.QueryRowContext(ctx,
			`SELECT current_setting('pg_stat_monitor.pgsm_enable_query_plan', true)`).Scan(&plans))
		if plans.String == "on" {
			source = pgfunc.PlanSourcePgStatMonitor
		}
	}

	name := "qp_capture_" + strings.ToLower(rand.Text())
	password := rand.Text()
	ident := cluster.createLogin(t, name, password)
	cluster.createDatabase(t, name)
	db := openTestDB(t, cluster.dsn, name)
	exec := func(t *testing.T, db *sql.DB, stmt string) {
		t.Helper()
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	setup := []string{
		"CREATE EXTENSION pg_stat_statements",
		"GRANT pg_monitor TO " + ident,
		"CREATE SCHEMA sample",
		"CREATE TABLE sample.readings (id integer, value integer)",
		"INSERT INTO sample.readings SELECT g, g % 1000 FROM pg_catalog.generate_series(1, 20000) g",
		"CREATE INDEX readings_value ON sample.readings (value)",
		"ANALYZE sample.readings",
		"GRANT USAGE ON SCHEMA sample TO " + ident,
		"GRANT SELECT ON sample.readings TO " + ident,
	}
	if provider == "pg_stat_monitor" {
		setup = append(setup, "CREATE EXTENSION pg_stat_monitor")
	}
	for _, stmt := range setup {
		exec(t, db, stmt)
	}

	// The workload runs as the job's role: default mode plans the statements of its own role.
	const statement = "SELECT count(*) FROM sample.readings WHERE value = 7"
	roleDSN := queryPlanTestRoleDSN(t, cluster.dsn, name, name, password)
	workload := openTestDB(t, roleDSN, "")
	run := func(t *testing.T) {
		t.Helper()
		for range 20 {
			exec(t, workload, statement)
		}
	}

	c := New()
	c.DSN, c.UpdateEvery, c.MaxStatements = roleDSN, 1, 100
	c.Functions.QueryPlan.History = true
	c.planHistory = newTestPlanHistory(t)
	now := time.Now()
	c.now = func() time.Time { return now }
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))
	require.NotNil(t, c.planCapture)

	var want pgfunc.CaptureStatement
	var queryID string
	// rank collects, then takes the ranking the collection queued for capture and runs its round.
	rank := func(t *testing.T, advance time.Duration) {
		t.Helper()
		now = now.Add(advance)
		require.NoError(t, collectCycle(t, c))
		var stmts []pgfunc.CaptureStatement
		select {
		case stmts = <-c.captureQueue:
		default:
			t.Fatal("the ranking queued no capture round")
		}
		require.Contains(t, stmts, want, "the test statement is charted")
		c.captureRound(ctx, stmts)
	}
	events := func(t *testing.T) []map[string]any {
		t.Helper()
		return queryPlanHistory(t, c.planHistory.root,
			`{"last": 10, "direction": "backward", "selections": {"PGPLAN_QUERYID": ["`+queryID+`"]}}`)
	}

	run(t)
	require.NoError(t, db.QueryRowContext(ctx, `
SELECT DISTINCT dbid, userid, queryid FROM pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND query LIKE 'SELECT count(*) FROM sample.readings%'`,
	).Scan(&want.DatabaseOID, &want.RoleOID, &want.QueryID))
	queryID = fmt.Sprint(want.QueryID)
	require.NoError(t, collectCycle(t, c))
	run(t)
	rank(t, statementReadEvery) // the first ranking is at the second statement read

	got := events(t)
	require.Len(t, got, 1)
	first := got[0]
	assert.Equal(t, pgfunc.PlanEventObserved, first["PGPLAN_EVENT"])
	assert.Equal(t, source, first["PGPLAN_SOURCE"])
	assert.Equal(t, name, first["PGPLAN_DATABASE"])
	assert.Equal(t, name, first["PGPLAN_USER"])
	assert.Contains(t, first["PGPLAN_PLAN"], "readings_value")
	require.NotEmpty(t, first["PGPLAN_FINGERPRINT"])

	exec(t, db, "DROP INDEX sample.readings_value")
	run(t) // a recorded plan is in use only once executions use it
	rank(t, statementRankEvery)

	got = events(t)
	require.Len(t, got, 2)
	changed := got[0]
	assert.Equal(t, pgfunc.PlanEventChanged, changed["PGPLAN_EVENT"])
	assert.Equal(t, source, changed["PGPLAN_SOURCE"])
	assert.Equal(t, first["PGPLAN_FINGERPRINT"], changed["PGPLAN_PREVIOUS_FINGERPRINT"])
	assert.NotEqual(t, first["PGPLAN_FINGERPRINT"], changed["PGPLAN_FINGERPRINT"])
	assert.Contains(t, changed["PGPLAN_PLAN"], "Seq Scan")
	assert.NotContains(t, changed["PGPLAN_PLAN"], "readings_value")
}
