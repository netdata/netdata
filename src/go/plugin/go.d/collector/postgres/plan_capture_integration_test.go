// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc"
)

// Run with NETDATA_POSTGRES_TEST_DSN, and NETDATA_POSTGRES_PGSM_TEST_DSN for pg_stat_monitor, naming isolated clusters
// that preload pg_stat_statements (and pg_stat_monitor). The test creates and drops its own role and database, whose
// encoding must be declared (not SQL_ASCII).
func TestPlanCapturePostgreSQL(t *testing.T) {
	for provider, env := range map[string]string{
		"pg_stat_statements": testDSNEnv,
		"pg_stat_monitor":    "NETDATA_POSTGRES_PGSM_TEST_DSN",
	} {
		t.Run(provider, func(t *testing.T) {
			testPlanCapture(t, openQueryPlanTestCluster(t, env), provider)
		})
	}
}

// testPlanCapture charts a statement through real collections, captures its plan after the ranking, and captures it
// again after its index is dropped: the second round records the change.
func testPlanCapture(t *testing.T, cluster testCluster, provider string) {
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
	other := name + "_other"
	password := rand.Text()
	ident := cluster.createLogin(t, name, password)
	// Created before the database, so its cleanup runs after the database and its grants are gone.
	otherIdent := cluster.createLogin(t, other, password)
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
		// Autovacuum would set the visibility map mid-test and turn the plan into an index-only scan: a real plan
		// change, but not the one the test makes.
		"CREATE TABLE sample.readings (id integer, value integer) WITH (autovacuum_enabled = false)",
		"INSERT INTO sample.readings SELECT g, g % 1000 FROM pg_catalog.generate_series(1, 20000) g",
		"CREATE INDEX readings_value ON sample.readings (value)",
		"VACUUM ANALYZE sample.readings",
		"GRANT USAGE ON SCHEMA sample TO " + ident + ", " + otherIdent,
		"GRANT SELECT ON sample.readings TO " + ident + ", " + otherIdent,
	}
	if provider == "pg_stat_monitor" {
		setup = append(setup, "CREATE EXTENSION pg_stat_monitor")
	}
	for _, stmt := range setup {
		exec(t, db, stmt)
	}

	// The job's role runs the test statement, which default mode plans. Another role, which cannot assume the job's
	// role, runs a second statement: only plan_all_statements plans it.
	const statement = "SELECT count(*) FROM sample.readings WHERE value = 7"
	const otherStatement = "SELECT count(*) FROM sample.readings WHERE id = 5"
	roleDSN := testRoleDSN(t, cluster.dsn, name, name, password)
	workload := openTestDB(t, roleDSN, "")
	otherWorkload := openTestDB(t, testRoleDSN(t, cluster.dsn, name, other, password), "")
	run := func(t *testing.T) {
		t.Helper()
		for range 20 {
			exec(t, workload, statement)
			exec(t, otherWorkload, otherStatement)
		}
	}
	identity := func(t *testing.T, role, condition string) pgfunc.CaptureStatement {
		t.Helper()
		var id pgfunc.CaptureStatement
		require.NoError(t, db.QueryRowContext(ctx, `
SELECT DISTINCT dbid, userid, queryid FROM pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND userid = (SELECT oid FROM pg_roles WHERE rolname = $1)
  AND query LIKE 'SELECT count(*) FROM sample.readings WHERE ' || $2 || ' = %'`, role, condition,
		).Scan(&id.DatabaseOID, &id.RoleOID, &id.QueryID))
		return id
	}

	history := newTestPlanHistory(t)
	newCollector := func(t *testing.T, job string, planAll bool) *Collector {
		t.Helper()
		c := New()
		c.Name, c.DSN, c.UpdateEvery, c.MaxStatements = job, roleDSN, 1, 100
		c.Functions.QueryPlan.History = true
		c.Functions.QueryPlan.PlanAllStatements = planAll
		c.planHistory = history
		require.NoError(t, c.Init(ctx))
		t.Cleanup(func() { c.Cleanup(context.Background()) })
		require.NoError(t, c.Check(ctx))
		require.NotNil(t, c.capture)
		return c
	}
	c := newCollector(t, "default", false)
	now := time.Now()
	c.now = func() time.Time { return now }

	var want, otherWant pgfunc.CaptureStatement
	// rank collects, then takes the ranking the collection queued for capture and runs its round.
	rank := func(t *testing.T, advance time.Duration) []pgfunc.CaptureStatement {
		t.Helper()
		now = now.Add(advance)
		require.NoError(t, collectCycle(t, c))
		var stmts []pgfunc.CaptureStatement
		select {
		case stmts = <-c.capture.queue:
		default:
			t.Fatal("the ranking queued no capture round")
		}
		require.Contains(t, stmts, want, "the test statement is charted")
		require.Contains(t, stmts, otherWant, "the other role's statement is charted")
		c.captureRound(ctx, stmts)
		return stmts
	}
	// settle reads the statements once before a workload, so the next ranking measures just that workload: a read more
	// than statementMaxWindows read intervals of real time after the previous one starts a new window without ranking,
	// and capture rounds and subtests take real time.
	settle := func(t *testing.T) {
		t.Helper()
		now = now.Add(statementReadEvery)
		require.NoError(t, collectCycle(t, c))
	}
	events := func(t *testing.T, job string, id pgfunc.CaptureStatement) []map[string]any {
		t.Helper()
		return queryPlanHistory(t, history.root, fmt.Sprintf(
			`{"last": 10, "direction": "backward", "selections": {"PGPLAN_JOB": [%q], "PGPLAN_QUERYID": ["%d"]}}`,
			job, id.QueryID))
	}
	// waitEvents returns the events once n are in the journal: the writer appends them in the background, in order.
	waitEvents := func(t *testing.T, job string, id pgfunc.CaptureStatement, n int) []map[string]any {
		t.Helper()
		var got []map[string]any
		require.Eventually(t, func() bool {
			got = events(t, job, id)
			return len(got) >= n
		}, 10*time.Second, 50*time.Millisecond)
		require.Len(t, got, n)
		return got
	}

	run(t)
	want, otherWant = identity(t, name, "value"), identity(t, other, "id")
	require.NoError(t, collectCycle(t, c))
	run(t)
	stmts := rank(t, statementReadEvery) // the first ranking is at the second statement read

	first := waitEvents(t, "default", want, 1)[0]
	assert.Equal(t, pgfunc.PlanEventObserved, first["PGPLAN_EVENT"])
	assert.Equal(t, source, first["PGPLAN_SOURCE"])
	assert.Equal(t, name, first["PGPLAN_DATABASE"])
	assert.Equal(t, name, first["PGPLAN_USER"])
	assert.Contains(t, first["PGPLAN_PLAN"], "readings_value")
	require.NotEmpty(t, first["PGPLAN_FINGERPRINT"])

	// The event names the statement as Query Plan lists it: the Plan Changes row link opens Query Plan on it.
	statementID, _ := first["PGPLAN_STATEMENT_ID"].(string)
	require.NotEmpty(t, statementID)
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	opened := router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Args: []string{"statement:" + statementID}})
	require.Equal(t, 200, opened.Status, opened.Message)
	var displayed funcapi.ParamOption
	for _, option := range queryPlanStatementOptions(t, opened) {
		if option.Default {
			displayed = option
		}
	}
	assert.Equal(t, statementID, displayed.ID, "Query Plan shows the event's statement")
	assert.True(t, strings.HasPrefix(displayed.Name, "SELECT count(*) FROM sample.readings WHERE value = "), displayed.Name)

	t.Run("history off", func(t *testing.T) {
		off := New()
		off.Name, off.DSN, off.UpdateEvery, off.MaxStatements = "off", roleDSN, 1, 100
		off.planHistory = history
		offNow := time.Now()
		off.now = func() time.Time { return offNow }
		require.NoError(t, off.Init(ctx))
		t.Cleanup(func() { off.Cleanup(context.Background()) })
		require.NoError(t, off.Check(ctx))
		require.Nil(t, off.capture)

		require.NoError(t, collectCycle(t, off))
		run(t)
		offNow = offNow.Add(statementReadEvery)
		require.NoError(t, collectCycle(t, off))
		assert.NotEmpty(t, off.stmts.selected, "the job charts statements")
		assert.Nil(t, off.capture, "rankings are not queued for capture")
		assert.Empty(t, events(t, "off", want))
	})

	t.Run("plan_all_statements", func(t *testing.T) {
		if source != pgfunc.PlanSourceGeneric {
			// Recorded plans are read from the view, not planned: the role decision does not apply.
			waitEvents(t, "default", otherWant, 1)
			return
		}
		wide := newCollector(t, "wide", true)
		wide.captureRound(ctx, stmts)
		got := waitEvents(t, "wide", otherWant, 1)
		assert.Equal(t, pgfunc.PlanEventObserved, got[0]["PGPLAN_EVENT"])
		assert.Equal(t, other, got[0]["PGPLAN_USER"])
		// The default round's events were written before the wide round's.
		assert.Empty(t, events(t, "default", otherWant), "default mode does not plan another role's statement")
	})

	// Other values of the statement: pg_stat_monitor keeps its latest text and its plans with the literals in them,
	// '-7'::integer among them. The plan keeps its fingerprint, so the round writes no event.
	settle(t)
	run(t)
	for _, value := range []string{"700", "-7"} {
		for range 20 {
			exec(t, workload, "SELECT count(*) FROM sample.readings WHERE value = "+value)
		}
	}
	rank(t, statementRankEvery)

	settle(t)
	exec(t, db, "DROP INDEX sample.readings_value")
	// A recorded plan is in use only once executions use it, and the statement's plan is the one with the most calls in
	// pg_stat_monitor's retained buckets: the sequential scan runs more often than the index scan did above.
	for range 4 {
		run(t)
	}
	rank(t, statementRankEvery)

	// The writer appends in order: once the change is in the journal, so is any event of the rounds before it.
	var got []map[string]any
	require.Eventually(t, func() bool {
		if got = events(t, "default", want); len(got) == 0 {
			return false
		}
		plan, _ := got[0]["PGPLAN_PLAN"].(string)
		return strings.Contains(plan, "Seq Scan")
	}, 10*time.Second, 50*time.Millisecond)
	require.Len(t, got, 2, "other values of the statement get no event")
	changed := got[0]
	assert.Equal(t, pgfunc.PlanEventChanged, changed["PGPLAN_EVENT"])
	assert.Equal(t, source, changed["PGPLAN_SOURCE"])
	assert.Equal(t, first["PGPLAN_FINGERPRINT"], changed["PGPLAN_PREVIOUS_FINGERPRINT"])
	assert.NotEqual(t, first["PGPLAN_FINGERPRINT"], changed["PGPLAN_FINGERPRINT"])
	assert.Contains(t, changed["PGPLAN_PLAN"], "Seq Scan")
	assert.NotContains(t, changed["PGPLAN_PLAN"], "readings_value")
	assert.Contains(t, changed["PGPLAN_PREVIOUS_PLAN"], "readings_value")
	assert.Contains(t, changed["MESSAGE"], " changed: ")
}

// A chart combines applications sharing a statement and counts only top-level executions on PostgreSQL 14+.
func TestPlanCaptureChartScope(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, "NETDATA_POSTGRES_PGSM_TEST_DSN")
	if cluster.version < 140000 {
		t.Skip("pg_stat_statements does not distinguish nesting before PostgreSQL 14")
	}
	ctx := t.Context()
	name, password := "qp_scope_"+strings.ToLower(rand.Text()), rand.Text()
	role := cluster.createLogin(t, name, password)
	database := cluster.createDatabase(t, name)
	db := openTestDB(t, cluster.dsn, name)
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	exec := func(stmt string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	exec("CREATE EXTENSION pg_stat_statements")
	exec("CREATE EXTENSION pg_stat_monitor")
	// Earlier tests share this cluster; start both views without their statements.
	exec("SELECT pg_stat_statements_reset()")
	exec("SELECT pg_stat_monitor_reset()")
	// With recording on in the reader, pg_stat_monitor hides SELECT rows with no plan ID.
	exec("ALTER DATABASE " + database + " SET pg_stat_monitor.pgsm_enable_query_plan = off")
	exec("GRANT pg_monitor TO " + role)
	exec("CREATE TABLE readings (id integer PRIMARY KEY, value integer)")
	exec("INSERT INTO readings SELECT g, g FROM generate_series(1, 20000) g")
	exec("ANALYZE readings")
	exec("GRANT SELECT ON readings TO " + role)

	c := New()
	c.DSN = testRoleDSN(t, cluster.dsn, name, name, password)
	c.Functions.QueryPlan.History = true
	c.planHistory = newTestPlanHistory(t)
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))

	const mixed = "SELECT id FROM readings WHERE id = 42"
	const nested = "SELECT value FROM readings WHERE id = 42"
	exec("SET pg_stat_monitor.pgsm_track = 'all'")
	exec("SET pg_stat_monitor.pgsm_enable_query_plan = on")
	exec("SET application_name = 'scope_recorded'")
	exec("SET ROLE " + role)
	exec(mixed)
	exec(nested)
	exec("SET enable_indexscan = off")
	exec("SET enable_bitmapscan = off")
	exec("DO $$ BEGIN EXECUTE '" + nested + "'; END $$")
	exec("RESET ROLE")
	exec("SET pg_stat_monitor.pgsm_enable_query_plan = off")
	exec("SET application_name = 'scope_unrecorded'")
	exec("SET ROLE " + role)
	for range 10 {
		exec(mixed)
	}
	exec("RESET ROLE")

	for _, tc := range []struct {
		name, column string
		mixedApps    bool
	}{
		{"lower-time application has the recorded plan", "id", true},
		{"nested execution has a different plan", "value", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var id pgfunc.CaptureStatement
			err := conn.QueryRowContext(ctx, `SELECT dbid, userid, queryid FROM pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND userid = (SELECT oid FROM pg_roles WHERE rolname = $1) AND toplevel
  AND query LIKE 'SELECT ' || $2 || ' FROM readings WHERE id = %'`, name, tc.column).
				Scan(&id.DatabaseOID, &id.RoleOID, &id.QueryID)
			require.NoError(t, err)
			var recordedTop, recordedNested int
			var unrecordedTime, recordedTime float64
			err = conn.QueryRowContext(ctx, `SELECT count(DISTINCT planid) FILTER (WHERE toplevel),
  count(DISTINCT planid) FILTER (WHERE NOT toplevel),
  coalesce(sum(total_exec_time) FILTER (WHERE planid IS NULL), 0),
  coalesce(sum(total_exec_time) FILTER (WHERE planid IS NOT NULL), 0)
FROM pg_stat_monitor WHERE dbid = $1 AND userid = $2 AND queryid = $3`, id.DatabaseOID, id.RoleOID, id.QueryID).
				Scan(&recordedTop, &recordedNested, &unrecordedTime, &recordedTime)
			require.NoError(t, err)
			require.Equal(t, 1, recordedTop)
			if tc.mixedApps {
				require.Greater(t, unrecordedTime, recordedTime)
			} else {
				require.Equal(t, 1, recordedNested)
			}
			var events []pgfunc.PlanEvent
			round, err := c.capture.plans.Round(ctx, time.Now(), []pgfunc.CaptureStatement{id}, func(ev pgfunc.PlanEvent) error {
				events = append(events, ev)
				return nil
			})
			require.NoError(t, err)
			require.Empty(t, round.Failed)
			require.Len(t, events, 1)
			assert.Equal(t, pgfunc.PlanSourcePgStatMonitor, events[0].Source)
			assert.Contains(t, events[0].Plan, "readings_pkey")
			assert.EqualValues(t, 1, events[0].Calls)
		})
	}
}

// pg_stat_monitor keeps a statement apart by application and client, and splits their time over buckets. An event
// names the application and client with the most time in all, not the one with the largest single row.
func TestPlanCaptureStatementIDPicksBusiestApplication(t *testing.T) {
	cluster := openQueryPlanTestCluster(t, "NETDATA_POSTGRES_PGSM_TEST_DSN")
	if cluster.version < 140000 {
		t.Skip("pg_stat_statements does not distinguish nesting before PostgreSQL 14")
	}
	ctx := t.Context()
	name, password := "qp_busiest_"+strings.ToLower(rand.Text()), rand.Text()
	role := cluster.createLogin(t, name, password)
	database := cluster.createDatabase(t, name)
	db := openTestDB(t, cluster.dsn, name)
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	exec := func(stmt string) {
		t.Helper()
		_, err := conn.ExecContext(ctx, stmt)
		require.NoError(t, err, stmt)
	}
	exec("CREATE EXTENSION pg_stat_statements")
	exec("CREATE EXTENSION pg_stat_monitor")
	// Earlier tests share this cluster; start both views without their statements.
	exec("SELECT pg_stat_statements_reset()")
	exec("SELECT pg_stat_monitor_reset()")
	// With recording on in the reader, pg_stat_monitor hides SELECT rows with no plan ID.
	exec("ALTER DATABASE " + database + " SET pg_stat_monitor.pgsm_enable_query_plan = off")
	exec("GRANT pg_monitor TO " + role)

	c := New()
	c.DSN = testRoleDSN(t, cluster.dsn, name, name, password)
	c.Functions.QueryPlan.History = true
	c.planHistory = newTestPlanHistory(t)
	require.NoError(t, c.Init(ctx))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(ctx))

	// The server keeps one-second buckets: "spread" runs in two buckets with less time in each than "burst" has in
	// its one, but with more time in all.
	exec("SET pg_stat_monitor.pgsm_enable_query_plan = off")
	exec("SET ROLE " + role)
	exec("SET application_name = 'spread'")
	exec("SELECT pg_catalog.pg_sleep(0.3)")
	time.Sleep(1100 * time.Millisecond)
	exec("SELECT pg_catalog.pg_sleep(0.3)")
	exec("SET application_name = 'burst'")
	exec("SELECT pg_catalog.pg_sleep(0.45)")
	exec("RESET ROLE")

	var id pgfunc.CaptureStatement
	err = conn.QueryRowContext(ctx, `SELECT dbid, userid, queryid FROM pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND userid = (SELECT oid FROM pg_roles WHERE rolname = $1) AND toplevel
  AND query LIKE 'SELECT pg_catalog.pg_sleep(%'`, name).
		Scan(&id.DatabaseOID, &id.RoleOID, &id.QueryID)
	require.NoError(t, err)
	var spreadRows int
	var spreadMax, spreadTotal, burstTotal float64
	err = conn.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE application_name = 'spread'),
  max(total_exec_time) FILTER (WHERE application_name = 'spread'),
  sum(total_exec_time) FILTER (WHERE application_name = 'spread'),
  sum(total_exec_time) FILTER (WHERE application_name = 'burst')
FROM pg_stat_monitor WHERE dbid = $1 AND userid = $2 AND queryid = $3 AND toplevel`, id.DatabaseOID, id.RoleOID, id.QueryID).
		Scan(&spreadRows, &spreadMax, &spreadTotal, &burstTotal)
	require.NoError(t, err)
	require.Equal(t, 2, spreadRows)
	require.Less(t, spreadMax, burstTotal)
	require.Greater(t, spreadTotal, burstTotal)

	var events []pgfunc.PlanEvent
	round, err := c.capture.plans.Round(ctx, time.Now(), []pgfunc.CaptureStatement{id}, func(ev pgfunc.PlanEvent) error {
		events = append(events, ev)
		return nil
	})
	require.NoError(t, err)
	require.Empty(t, round.Failed)
	require.Len(t, events, 1)
	rowID, err := base64.RawURLEncoding.DecodeString(events[0].StatementID)
	require.NoError(t, err)
	assert.Contains(t, string(rowID), `"spread"`)
}
