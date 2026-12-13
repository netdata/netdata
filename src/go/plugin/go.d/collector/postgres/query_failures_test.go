// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func pgError(severity, code string) *pgconn.PgError {
	return &pgconn.PgError{
		Severity:            severity,
		SeverityUnlocalized: severity,
		Code:                code,
		Message:             "mock " + code,
	}
}

// refusedConnectError returns the error pgx reports when the server refuses the connection.
func refusedConnectError(t *testing.T) error {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().(*net.TCPAddr)
	require.NoError(t, ln.Close())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pgconn.Connect(ctx, fmt.Sprintf("postgres://netdata@127.0.0.1:%d/postgres?sslmode=disable", addr.Port))
	if conn != nil {
		_ = conn.Close(ctx)
	}
	var connectErr *pgconn.ConnectError
	require.ErrorAs(t, err, &connectErr)
	return err
}

func TestQueryErrorClassification(t *testing.T) {
	tests := map[string]struct {
		err      error
		lost     bool
		timedOut bool
	}{
		"refused connection":         {err: refusedConnectError(t), lost: true},
		"statement error":            {err: pgError("ERROR", "55000")},
		"wrapped statement error":    {err: fmt.Errorf("querying: %w", pgError("ERROR", "42501"))},
		"session ended":              {err: pgError("FATAL", "57P01"), lost: true},
		"server panic":               {err: pgError("PANIC", "XX000"), lost: true},
		"connection exception class": {err: pgError("ERROR", "08006"), lost: true},
		"severity before 9.6 (no unlocalized field)": {
			err: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "57P01",
			},
			lost: true,
		},
		"bad connection":    {err: driver.ErrBadConn, lost: true},
		"connection done":   {err: sql.ErrConnDone, lost: true},
		"connection closed": {err: pgconn.ErrConnClosed, lost: true},
		"unexpected EOF":    {err: io.ErrUnexpectedEOF, lost: true},
		"connection reset": {
			err: &net.OpError{
				Op:  "read",
				Net: "tcp",
				Err: syscall.ECONNRESET,
			},
			lost: true,
		},
		"context deadline": {err: context.DeadlineExceeded, timedOut: true},
		"network timeout": {
			err: &net.OpError{
				Op:  "read",
				Net: "tcp",
				Err: os.ErrDeadlineExceeded,
			},
			timedOut: true,
		},
		"no rows": {err: sql.ErrNoRows},
		"scan error": {
			err: errors.New("sql: Scan error on column index 0: converting NULL to int64 is unsupported"),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.lost, connectionLost(tc.err), "connectionLost")
			assert.Equal(t, tc.timedOut, queryTimedOut(tc.err), "queryTimedOut")
		})
	}
}

func TestQueryStatus_Backoff(t *testing.T) {
	const interval = 10 * time.Second
	start := time.Unix(1_800_000_000, 0)
	key := queryKey{
		op: opWALWrites,
	}
	s := newQueryStatus()

	var delays []time.Duration
	now := start
	for range 70 {
		d := s.failed(key, now, interval)
		delays = append(delays, d)
		now = now.Add(d)
	}
	assert.Equal(
		t,
		[]time.Duration{
			10 * time.Second,
			20 * time.Second,
			40 * time.Second,
			80 * time.Second,
			160 * time.Second,
			queryRetryMax,
			queryRetryMax,
		},
		delays[:7],
	)
	assert.Equal(t, queryRetryMax, delays[len(delays)-1])

	// A query that runs less often than queryRetryMax waits for its next run.
	slow := queryKey{
		op: opBloat,
	}
	assert.Equal(t, 10*time.Minute, s.failed(slow, start, 10*time.Minute))
	assert.Equal(t, 10*time.Minute, s.failed(slow, start, 10*time.Minute))
	s.succeeded(slow)

	s.succeeded(key)
	assert.True(t, s.due(key, start, interval))
	assert.Equal(t, interval, s.failed(key, start, interval), "a success resets the delay")

	// Half an interval absorbs scheduling jitter.
	assert.False(t, s.due(key, start.Add(interval/2-time.Millisecond), interval))
	assert.True(t, s.due(key, start.Add(interval/2), interval))
	assert.True(t, s.due(queryKey{
		op: opCheckpoints,
	}, start, interval), "another query has its own state")

	s.failed(queryKey{
		op:       opIndexStats,
		database: "app",
	}, start, interval)
	s.failed(queryKey{
		op:       opBloat,
		database: "app",
	}, start, interval)
	s.failed(queryKey{
		op:       opIndexStats,
		database: "other",
	}, start, interval)
	s.forgetDatabase("app")
	assert.ElementsMatch(
		t,
		[]queryKey{key, {op: opIndexStats, database: "other"}},
		slices.Collect(maps.Keys(s.backoff)),
	)
}

// failureHarness collects from a mock PostgreSQL 14 primary as a regular user, one update interval per cycle.
type failureHarness struct {
	t    *testing.T
	c    *Collector
	mock sqlmock.Sqlmock
	now  time.Time
}

func newFailureHarness(t *testing.T) *failureHarness {
	t.Helper()
	db, mock := newMock(t)
	c := New()
	c.db, c.UpdateEvery = db, 1
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	require.NoError(t, c.Init(context.Background()))
	h := &failureHarness{
		t:    t,
		c:    c,
		mock: mock,
		now:  time.Unix(1_800_000_000, 0),
	}
	c.now = func() time.Time { return h.now }
	t.Cleanup(func() { assert.NoError(t, mock.ExpectationsWereMet()) })
	return h
}

// collect expects the queries (with the fail and skip of expectQueries) and runs one collection cycle that reaches
// the pg_stat_statements detection of the first Collect.
func (h *failureHarness) collect(
	queries []mockQuery,
	fail map[string]error,
	skip map[string]bool,
) (map[string]float64, error) {
	h.t.Helper()
	first := h.c.server.version == 0
	expectQueries(h.t, h.mock, queries, fail, skip)
	if first {
		expectStatementsNotInstalled(h.t, h.mock)
	}
	var injected int
	for _, q := range queries {
		if _, ok := fail[q.query]; ok && !skip[q.query] {
			injected++
		}
	}
	failures := make(map[queryKey]int)
	for key, b := range h.c.queries.backoff {
		failures[key] = b.failures
	}

	err := collectCycle(h.t, h.c)

	// Each injected failure, and nothing else, delays its query: a query the test did not plan fails too.
	var failed int
	for key, b := range h.c.queries.backoff {
		if b.failures > failures[key] {
			failed++
		}
	}
	assert.Equal(h.t, injected, failed, "collection queries that failed in this cycle")
	h.now = h.now.Add(h.c.updateInterval())
	return committedSeries(h.c), err
}

// without returns series without those whose key drop matches; it requires drop to match at least one.
func without(t *testing.T, series map[string]float64, drop func(key string) bool) map[string]float64 {
	t.Helper()
	out := maps.Clone(series)
	maps.DeleteFunc(out, func(key string, _ float64) bool { return drop(key) })
	require.Less(t, len(out), len(series), "no series to drop")
	return out
}

// hasPrefix matches the series keys whose metric name starts with one of the prefixes.
func hasPrefix(prefixes ...string) func(key string) bool {
	return func(key string) bool {
		return slices.ContainsFunc(prefixes, func(p string) bool { return strings.HasPrefix(key, p) })
	}
}

func TestCollector_QueryFailureLeavesItsMetricsUnwritten(t *testing.T) {
	baseline, err := newFailureHarness(t).collect(primaryCycleQueries(true), nil, nil)
	require.NoError(t, err)

	tests := map[string]struct {
		query string
		err   error
		drop  func(key string) bool
	}{
		"WAL control functions refused": {
			query: queryWALWrites(140004), err: pgError("ERROR", "55000"), drop: hasPrefix("wal_writes"),
		},
		"no permission for checkpoints": {
			query: queryCheckpoints(140004), err: pgError("ERROR", "42501"),
			drop: hasPrefix("checkpoint", "buffers_", "maxwritten_clean"),
		},
		"autovacuum workers time out": {
			query: queryAutovacuumWorkers(), err: context.DeadlineExceeded, drop: hasPrefix("autovacuum_"),
		},
		"running time histograms fail": {
			query: queryXactQueryRunningTime(), err: pgError("ERROR", "42703"),
			drop: hasPrefix("transaction_running_time_hist", "query_running_time_hist"),
		},
		"database locks fail": {
			query: queryDatabaseLocks(), err: pgError("ERROR", "42501"), drop: hasPrefix("db_lock_mode_", "locks_utilization"),
		},
		"replication lag fails": {
			query: queryReplicationStandbyAppLag(), err: pgError("ERROR", "42501"),
			drop: func(key string) bool {
				name, _, _ := strings.Cut(key, "{")
				return strings.HasPrefix(name, "repl_") && strings.HasSuffix(name, "_lag_time")
			},
		},
		// No database was listed yet, so no database series is written.
		"database statistics fail in the first cycle": {
			query: queryDatabaseStats(), err: pgError("ERROR", "42501"), drop: hasPrefix("db_", "databases_count"),
		},
		// A database with its own connection limit keeps its utilization.
		"max connections setting fails": {
			query: querySettingsMaxConnections(), err: pgError("ERROR", "42501"),
			drop: hasPrefix("server_connections_available", "server_connections_utilization",
				seriesKey("db_numbackends_utilization", "database", "production")),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := newFailureHarness(t).collect(primaryCycleQueries(true), map[string]error{tc.query: tc.err}, nil)
			require.NoError(t, err)
			assert.Equal(t, without(t, baseline, tc.drop), got)
		})
	}
}

func TestCollector_FailingQueryBacksOff(t *testing.T) {
	h := newFailureHarness(t)
	walWrites := queryWALWrites(140004)
	refused := map[string]error{walWrites: pgError("ERROR", "55000")}

	// Delays of one, then two update intervals: the third cycle skips the query, the fourth retries it.
	for i, step := range []struct {
		fail map[string]error
		skip map[string]bool
		// failures counts the query's consecutive failures after the cycle; the query is written when it is 0.
		failures int
	}{
		{fail: refused, failures: 1},
		{fail: refused, failures: 2},
		{skip: map[string]bool{walWrites: true}, failures: 2},
		{},
		{},
	} {
		mx, err := h.collect(primaryCycleQueries(i == 0), step.fail, step.skip)
		require.NoError(t, err, "cycle %d", i+1)
		assert.Contains(t, mx, "server_uptime", "cycle %d", i+1)
		var failures int
		if b := h.c.queries.backoff[queryKey{
			op: opWALWrites,
		}]; b != nil {
			failures = b.failures
		}
		assert.Equal(t, step.failures, failures, "cycle %d", i+1)
		if step.failures == 0 {
			assert.Contains(t, mx, "wal_writes", "cycle %d", i+1)
		} else {
			assert.NotContains(t, mx, "wal_writes", "cycle %d", i+1)
		}
	}
}

func TestCollector_SettingsReadAgainUntilBothSucceed(t *testing.T) {
	h := newFailureHarness(t)
	settings := []mockQuery{
		{querySettingsMaxConnections(), dataVer140004SettingsMaxConnections},
		{querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld},
	}
	mx, err := h.collect(
		primaryCycleQueries(true),
		map[string]error{querySettingsMaxConnections(): pgError("ERROR", "42501")},
		nil,
	)
	require.NoError(t, err)
	assert.NotContains(t, mx, "server_connections_utilization")
	assert.Contains(t, mx, "locks_utilization")
	assert.True(t, h.c.server.settingsCheckedAt.IsZero(), "a failed read leaves the settings due")

	bothRead := h.now
	cycle := primaryCycleQueries(false)
	mx, err = h.collect(slices.Concat(cycle[:1], settings, cycle[1:]), nil, nil)
	require.NoError(t, err)
	assert.Contains(t, mx, "server_connections_utilization")
	assert.Equal(t, bothRead, h.c.server.settingsCheckedAt)

	// Both settings read: the next read is due after recheckSettingsInterval.
	_, err = h.collect(primaryCycleQueries(false), nil, nil)
	require.NoError(t, err)
	assert.Equal(t, bothRead, h.c.server.settingsCheckedAt)
	assert.Empty(t, h.c.queries.backoff)
}

func TestCollector_SlowQueryFailureWaitsForItsNextRun(t *testing.T) {
	h := newFailureHarness(t)
	start := h.now
	_, err := h.collect(
		primaryCycleQueries(true),
		map[string]error{
			queryStatUserTables(false):  pgError("ERROR", "42501"),
			queryBloat(false):           pgError("ERROR", "57014"),
			queryColumnNullStats(false): pgError("ERROR", "42501"),
		},
		nil,
	)
	require.NoError(t, err)

	retryIn := func() map[operation]time.Duration {
		delays := make(map[operation]time.Duration)
		for key, b := range h.c.queries.backoff {
			delays[key.op] = b.retryAt.Sub(start)
		}
		return delays
	}
	// The bloat and column statistics queries run every slowQueriesInterval, the table statistics every cycle.
	assert.Equal(
		t,
		map[operation]time.Duration{
			opTableStats:  time.Second,
			opBloat:       slowQueriesInterval,
			opNullColumns: slowQueriesInterval,
		},
		retryIn(),
	)
}

func TestCollector_FailedReadDiscardsItsRows(t *testing.T) {
	clean := newFailureHarness(t)
	_, err := clean.collect(primaryCycleQueries(true), nil, nil)
	require.NoError(t, err)
	baseline, err := clean.collect(primaryCycleQueries(false), nil, nil)
	require.NoError(t, err)

	// The second cycle's query fails after its first row ("postgres"); the databases stay listed.
	tests := map[string]struct {
		query string
		drop  func(key string) bool
	}{
		"database statistics": {
			query: queryDatabaseStats(),
			drop: hasPrefix("db_numbackends", "db_xact_", "db_blks_", "db_tup_", "db_temp_", "db_deadlocks",
				"databases_count"),
		},
		"database size": {
			query: queryDatabaseSize(140004), drop: hasPrefix("db_size"),
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFailureHarness(t)
			_, err := h.collect(primaryCycleQueries(true), nil, nil)
			require.NoError(t, err)
			fail := map[string]error{tc.query: failAfterFirstRow{pgError("ERROR", "57014")}}
			got, err := h.collect(primaryCycleQueries(false), fail, nil)
			require.NoError(t, err)
			assert.Equal(t, without(t, baseline, tc.drop), got)
		})
	}
}

func TestCollector_FailedConflictsReadDiscardsItsRows(t *testing.T) {
	c := New()
	c.UpdateEvery = 1
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db, c.server.version, c.server.inRecovery = db, 140004, true
	now := time.Unix(1_800_000_000, 0)
	conflicts := seriesKey("db_confl_lock", "database", "postgres")

	for i, rows := range []*sqlmock.Rows{
		mustMockRows(t, dataVer140004DatabaseConflicts),
		mustMockRows(t, dataVer140004DatabaseConflicts).RowError(1, pgError("ERROR", "57014")),
	} {
		c.resetMetrics()
		mockExpect(t, mock, queryDatabaseStats(), dataVer140004DatabaseStats)
		runCollectionQuery(t, c, opDatabaseStats, c.collectDatabaseStats)
		mock.ExpectQuery(queryDatabaseConflicts()).WillReturnRows(rows)
		require.NoError(
			t,
			c.runQuery(now.Add(time.Duration(i)*time.Second), opDatabaseConflicts, c.collectDatabaseConflicts),
		)
		mx := publishCycle(t, c)
		if i == 0 {
			assert.Contains(t, mx, conflicts)
		} else {
			assert.NotContains(t, mx, conflicts, "rows read before the failure are discarded")
		}
	}
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestCollector_FailedListingKeepsEntities(t *testing.T) {
	h := newFailureHarness(t)
	_, err := h.collect(primaryCycleQueries(true), nil, nil)
	require.NoError(t, err)
	db := h.c.mx.dbs["postgres"]
	require.NotNil(t, db)
	app := h.c.mx.replApps["walreceiver"]
	require.NotNil(t, app)

	mx, err := h.collect(primaryCycleQueries(false), map[string]error{
		queryDatabaseStats():                    pgError("ERROR", "42501"),
		queryReplicationStandbyAppDelta(140004): pgError("ERROR", "55000"),
	}, nil)
	require.NoError(t, err)
	assert.NotContains(t, mx, seriesKey("db_xact_commit", "database", "postgres"))
	assert.NotContains(t, mx, "databases_count")
	assert.Contains(t, mx, seriesKey("db_size", "database", "postgres"))
	assert.Contains(t, mx, seriesKey("db_lock_mode_AccessShareLock_held", "database", "postgres"))
	assert.NotContains(t, mx, seriesKey("repl_standby_app_wal_sent_lag_size", "application", "walreceiver"))
	assert.Contains(t, mx, seriesKey("repl_standby_app_wal_write_lag_time", "application", "walreceiver"))
	assert.Same(t, db.inst, h.c.mx.dbs["postgres"].inst)
	assert.Same(t, app.inst, h.c.mx.replApps["walreceiver"].inst)

	mx, err = h.collect(primaryCycleQueries(false), nil, nil)
	require.NoError(t, err)
	assert.Contains(t, mx, seriesKey("db_xact_commit", "database", "postgres"))
	assert.Contains(t, mx, seriesKey("repl_standby_app_wal_sent_lag_size", "application", "walreceiver"))
}

func TestCollector_CycleFails(t *testing.T) {
	// queriesUntil returns the first cycle's queries up to and including query.
	queriesUntil := func(query string) []mockQuery {
		qs := primaryCycleQueries(true)
		i := slices.IndexFunc(qs, func(q mockQuery) bool { return q.query == query })
		require.GreaterOrEqual(t, i, 0)
		return qs[:i+1]
	}
	tests := map[string]struct {
		queries []mockQuery
		fail    map[string]error
	}{
		"session ended": {
			queries: queriesUntil(queryCheckpoints(140004)),
			fail:    map[string]error{queryCheckpoints(140004): pgError("FATAL", "57P01")},
		},
		"reconnect refused": {
			queries: queriesUntil(queryServerUptime()),
			fail:    map[string]error{queryServerUptime(): refusedConnectError(t)},
		},
		"settings read on a lost connection": {
			queries: queriesUntil(querySettingsMaxLocksHeld()),
			fail:    map[string]error{querySettingsMaxLocksHeld(): io.ErrUnexpectedEOF},
		},
		"second timeout": {
			queries: queriesUntil(queryXactQueryRunningTime()),
			fail: map[string]error{
				queryAutovacuumWorkers():    context.DeadlineExceeded,
				queryXactQueryRunningTime(): context.DeadlineExceeded,
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newFailureHarness(t)
			expectQueries(t, h.mock, tc.queries, tc.fail, nil)
			assert.Error(t, collectCycle(t, h.c))
			assert.Empty(t, committedSeries(h.c))
		})
	}
}

func TestCollector_NullWALWritesNotWritten(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(context.Background()))
	db, mock := newMock(t)
	c.db, c.server.version = db, 140004
	for _, tc := range []struct {
		value   driver.Value
		written bool
	}{{nil, false}, {int64(24103144), true}} {
		c.resetMetrics()
		mock.ExpectQuery(queryWALWrites(140004)).
			WillReturnRows(sqlmock.NewRows([]string{"wal_writes"}).AddRow(tc.value))
		runCollectionQuery(t, c, opWALWrites, c.collectWALWrites)
		mx := publishCycle(t, c)
		if tc.written {
			assert.Equal(t, 24103144.0, mx["wal_writes"])
		} else {
			assert.NotContains(t, mx, "wal_writes")
		}
	}
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestCollector_DatabaseQueryFailures(t *testing.T) {
	c := New()
	c.UpdateEvery = 1
	require.NoError(t, c.Init(context.Background()))
	now := time.Unix(1_800_000_000, 0)
	var runs int
	run := func(err error) func() error {
		return func() error { runs++; return err }
	}

	assert.False(t, c.runDatabaseQuery(now, opIndexStats, time.Second, "app", run(pgError("ERROR", "42501"))))
	assert.False(
		t,
		c.runDatabaseQuery(now.Add(400*time.Millisecond), opIndexStats, time.Second, "app", run(nil)),
		"waits for the retry",
	)
	assert.Equal(t, 1, runs)
	assert.True(t, c.runDatabaseQuery(now.Add(time.Second), opIndexStats, time.Second, "app", run(nil)))
	assert.Empty(t, c.queries.backoff)

	// A connection failure is tried again in the next cycle.
	assert.False(t, c.runDatabaseQuery(now, opBloat, time.Second, "app", run(pgError("FATAL", "57P01"))))
	assert.Empty(t, c.queries.backoff)

	// A database that is no longer collected forgets its failures.
	c.runDatabaseQuery(now, opIndexStats, time.Second, "app", run(pgError("ERROR", "42501")))
	c.secondaryDBs["app"] = &secondaryDB{}
	c.removeSecondaryDatabase("app", c.secondaryDBs["app"])
	assert.Empty(t, c.queries.backoff)
}

func TestCollector_FailedDatabaseListingKeepsDatabases(t *testing.T) {
	c := New()
	c.UpdateEvery = 1
	require.NoError(t, c.Init(context.Background()))
	primary, pm := newMock(t)
	secondary, sm := newMock(t)
	c.db, c.dbSelector = primary, matcher.TRUE()
	c.secondaryDBs["app"] = &secondaryDB{
		db: secondary,
	}
	now := time.Unix(1_800_000_000, 0)

	c.resetMetrics()
	pm.ExpectQuery(queryConnectableDatabases()).WillReturnError(pgError("ERROR", "42501"))
	require.NoError(t, c.refreshSecondaryDatabases(now))
	assert.Contains(t, c.secondaryDBs, "app")

	c.resetMetrics()
	pm.ExpectQuery(queryConnectableDatabases()).WillReturnRows(sqlmock.NewRows([]string{"datname"}))
	sm.ExpectClose()
	require.NoError(t, c.refreshSecondaryDatabases(now.Add(time.Second)))
	assert.NotContains(t, c.secondaryDBs, "app")
	assert.NoError(t, pm.ExpectationsWereMet())
	assert.NoError(t, sm.ExpectationsWereMet())
}
