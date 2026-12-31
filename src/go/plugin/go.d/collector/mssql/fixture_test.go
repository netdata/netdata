// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartemit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newMockDB returns a server that answers only the expected queries. Its test fails when one of them is not sent.
func newMockDB(t *testing.T) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	return newMatchingMockDB(t, sqlmock.QueryMatcherRegexp)
}

// newMatchingMockDB is newMockDB with another way to compare the text of a query with the expected one.
func newMatchingMockDB(t *testing.T, matcher sqlmock.QueryMatcher) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(matcher))
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
	})
	return db, mock
}

// mockCollector returns a collector whose metrics pool is a mock that expects queries in any order.
func mockCollector(t testing.TB) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	db, mock := newStrictMock(t)
	c.db = db
	t.Cleanup(func() {
		c.Cleanup(t.Context())
		assert.Nil(t, c.db)
		assert.ErrorContains(t, db.Ping(), "database is closed")
		require.NoError(t, mock.ExpectationsWereMet())
	})
	return c, mock
}

// strictMock fails the test when a query is not an expected one. The collector goes on without the metrics of a query
// that fails, so that the error of the mock alone would stay unnoticed. Like the driver, it gives up the connection
// after a timeout or a network error.
type strictMock struct {
	mockConn
	t       testing.TB
	matched bool // the current query is an expected one
	lost    bool
}

type mockConn interface {
	driver.Conn
	driver.ExecerContext
	driver.QueryerContext
	driver.NamedValueChecker
}

func newStrictMock(t testing.TB) (*sql.DB, sqlmock.Sqlmock) {
	t.Helper()
	m := &strictMock{
		t: t,
	}
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(m))
	require.NoError(t, err)
	_ = db.Close() // the pool below uses the connection of the mock
	mock.MatchExpectationsInOrder(false)
	m.mockConn = mock.(mockConn)
	return sql.OpenDB(m), mock
}

func (m *strictMock) Connect(context.Context) (driver.Conn, error) {
	m.lost = false
	return m, nil
}

func (m *strictMock) IsValid() bool { return !m.lost }

func (m *strictMock) Close() error { return nil }

func (m *strictMock) Driver() driver.Driver { return nil }

func (m *strictMock) Match(expected, actual string) error {
	err := sqlmock.QueryMatcherEqual.Match(expected, actual)
	m.matched = err == nil
	return err
}

func (m *strictMock) QueryContext(
	ctx context.Context,
	query string,
	args []driver.NamedValue,
) (driver.Rows, error) {
	m.matched = false
	rows, err := m.mockConn.QueryContext(ctx, query, args)
	if !m.matched {
		m.t.Errorf("unexpected query: %v", err)
	}
	if m.lost {
		m.t.Errorf("query on a lost connection: %s", query)
	}
	m.lost = ctx.Err() != nil || errors.Is(err, io.ErrUnexpectedEOF)
	return rows, err
}

func collectCycle(t testing.TB, c *Collector, ctx context.Context) error {
	t.Helper()
	return runCycle(t, c, ctx, c.Collect)
}

func runCycle(t testing.TB, c *Collector, ctx context.Context, collect func(context.Context) error) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// onlyParts limits the cycles of the collector to the named parts, in this order.
func onlyParts(t testing.TB, c *Collector, names ...string) {
	t.Helper()
	parts := make([]part, 0, len(names))
	for _, name := range names {
		i := slices.IndexFunc(c.parts, func(p part) bool { return p.name == name })
		require.NotEqual(t, -1, i, name)
		parts = append(parts, c.parts[i])
	}
	c.parts = parts
}

// runParts runs the named parts as a cycle does, without the sessions that a cycle reads first.
func runParts(t testing.TB, c *Collector, names ...string) error {
	t.Helper()
	all := c.parts
	onlyParts(t, c, names...)
	defer func() { c.parts = all }()
	return runCycle(t, c, t.Context(), func(ctx context.Context) error {
		if err := c.connect(ctx); err != nil {
			return err
		}
		defer c.disconnect()
		return c.collectParts(ctx)
	})
}

// The fixtures below return every column with a distinct value, so that swapped columns or
// instruments are observable.

// sqlServer is what the sessions query tells about the server.
type sqlServer struct {
	version string
	started time.Time
	hadr    bool
}

var (
	standalone = sqlServer{version: "16.0", started: serverStart}
	agReplica  = sqlServer{version: "16.0", started: serverStart, hadr: true}
)

func expectSessions(mock sqlmock.Sqlmock, server sqlServer) {
	mock.ExpectQuery(querySessions).
		WillReturnRows(sessionRows().AddRow(server.started, 15, 26, server.version, 3, server.hadr))
}

func sessionRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"server_start", "user", "system", "version", "edition", "hadr"})
}

func expectAllMetrics(mock sqlmock.Sqlmock) {
	expectRequiredOn(mock, agReplica)
	expectOptional(mock)
	expectJobInventory(mock).WillReturnRows(jobRows().AddRow("J1", "nightly", 1))
	mock.ExpectQuery(queryJobLastExecutions).WillReturnRows(historyRows().AddRow("j1", 1, 56, 107, 1))
	mock.ExpectQuery(queryJobCurrentExecutions).WillReturnRows(activityRows().AddRow("J1", 25))
	expectReplication(mock)
	expectAvailabilityGroup(mock)
	expectLocks(mock)
}

// expectRequired covers the areas that every login of a working job can read.
func expectRequired(mock sqlmock.Sqlmock) { expectRequiredOn(mock, standalone) }

func expectRequiredOn(mock sqlmock.Sqlmock, server sqlServer) {
	expectInstance(mock, server)
	expectDatabases(mock)
	expectDatabaseIO(mock, appIORows(11000, 100, 15, 200, 18, 10, 10, 40, 12))
	expectWaits(mock)
}

func expectInstance(mock sqlmock.Sqlmock, server sqlServer) {
	expectSessions(mock, server)
	expectOldestTransaction(mock, 725)
	mock.ExpectQuery(queryProcessMemory).WillReturnRows(processMemoryRows())
	mock.ExpectQuery(queryOSMemory).WillReturnRows(osMemoryRows())
	mock.ExpectQuery(queryPerformanceCounters).WillReturnRows(allCounterRows())
}

// expectOldestTransaction covers a user session whose transaction has the given age in seconds. The transactions of a
// system session and of no session are older.
func expectOldestTransaction(mock sqlmock.Sqlmock, age int) {
	started := sqlmock.NewRows([]string{"transaction", "started", "now"})
	for transaction, age := range map[int]int{901: 9000, 902: age - 1, 903: age, 904: 9999} {
		started.AddRow(transaction, serverStart, serverStart.Add(time.Duration(age)*time.Second))
	}
	mock.ExpectQuery(mssqlfunc.QueryOldestTransaction).WillReturnRows(
		sqlmock.NewRows([]string{"session"}).AddRow(9),
		sqlmock.NewRows([]string{"session", "transaction"}).
			AddRow(9, 901).
			AddRow(51, 902).
			AddRow(52, 903).
			AddRow(53, 905),
		started.AddRow(905, nil, serverStart), // without a start
	)
}

func processMemoryRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"resident", "virtual", "utilization", "faults"}).AddRow(352, 440, 80, 4000)
}

func osMemoryRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"used", "available", "page_used", "page_available"}).AddRow(765, 235, 510, 490)
}

// requiredCounterRows has the counters without which detection fails, on a named instance.
func requiredCounterRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"object", "counter", "instance", "value"}).
		AddRow("MSSQL$PROD:SQL Statistics", "Batch Requests/sec", "", 502).
		AddRow("MSSQL$PROD:SQL Errors", "Errors/sec", "User Errors", 52).
		AddRow("MSSQL$PROD:Access Methods", "Page Splits/sec", "", 161)
}

// allCounterRows also has rows from other objects with the same counter.
func allCounterRows() *sqlmock.Rows {
	rows := requiredCounterRows()
	for _, r := range []struct {
		object, name, instance string
		value                  int64
	}{
		{"SQL Statistics", "SQL Compilations/sec", "", 20},
		{"SQL Statistics", "SQL Re-Compilations/sec", "", 9},
		{"SQL Statistics", "Auto-Param Attempts/sec", "", 15},
		{"SQL Statistics", "Safe Auto-Params/sec", "", 12},
		{"SQL Statistics", "Failed Auto-Params/sec", "", 3},
		{"SQL Errors", "Errors/sec", "Info Errors", 630},
		{"SQL Errors", "Errors/sec", "DB Offline Errors", 4},
		{"SQL Errors", "Errors/sec", "Kill Connection Errors", 2},
		{"Buffer Manager", "Page reads/sec", "", 15},
		{"Buffer Manager", "Page writes/sec", "", 22},
		{"Buffer Manager", "Buffer cache hit ratio", "", 43},
		{"Buffer Manager", "Buffer cache hit ratio base", "", 50},
		{"Buffer Manager", "Checkpoint pages/sec", "", 25},
		{"Buffer Manager", "Page life expectancy", "", 333},
		{"Buffer Node", "Page life expectancy", "000", 111},
		{"Buffer Manager", "Lazy writes/sec", "", 17},
		{"Buffer Manager", "Page lookups/sec", "", 222},
		{"Memory Manager", "Total Server Memory (KB)", "", 1024},
		{"Memory Manager", "Connection Memory (KB)", "", 78},
		{"Memory Manager", "Memory Grants Pending", "", 5},
		{"Memory Manager", "External benefit of memory", "", 7},
		{"Databases", "Active Transactions", "AppDB", 13},
		{"Databases", "Transactions/sec", "AppDB", 241},
		{"Databases", "Write Transactions/sec", "AppDB", 84},
		{"Databases", "Backup/Restore Throughput/sec", "AppDB", 555},
		{"Databases", "Log Bytes Flushed/sec", "AppDB", 290},
		{"Databases", "Log Flushes/sec", "AppDB", 7},
		{"Databases", "Log Growths", "AppDB", 94},
		{"Databases", "Log Shrinks", "AppDB", 2},
		{"Databases", "Log File(s) Used Size (KB)", "AppDB", 257},
		{"Databases", "Log Truncations", "AppDB", 3},
		{"Databases", "Log File(s) Size (KB)", "AppDB", 1024},
		{"Locks", "Number of Deadlocks/sec", "OBJECT", 9},
		{"Locks", "Lock Waits/sec", "OBJECT", 20},
		{"Locks", "Lock Timeouts/sec", "OBJECT", 8},
		{"Locks", "Lock Requests/sec", "OBJECT", 301},
	} {
		// The server returns only the counters that the query asks for.
		if strings.Contains(queryPerformanceCounters, "'"+r.name+"'") {
			rows.AddRow("MSSQL$PROD:"+r.object, r.name, r.instance, r.value)
		}
	}
	return rows
}

func databaseStatusRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "name", "state", "is_read_only"})
}

func expectDatabases(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryDatabaseSize).
		WillReturnRows(sqlmock.NewRows([]string{"database", "size"}).AddRow("AppDB", 9000))
	mock.ExpectQuery(queryDatabaseStatus).WillReturnRows(databaseStatusRows().
		AddRow(5, "AppDB", 0, false).
		AddRow(6, "model_hidden", 1, true))
}

var serverStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// ioRows are the files of databases and their I/O, which the collector reads with two queries.
type ioRows struct{ files, io *sqlmock.Rows }

func databaseIORows() *ioRows {
	return &ioRows{
		files: sqlmock.NewRows([]string{"id", "file_id", "guid", "type"}),
		io: sqlmock.NewRows([]string{
			"id", "database", "sample_ms", "file_id", "handle", "reads", "read_ms", "writes", "write_ms",
		}),
	}
}

func (r *ioRows) AddRow(
	database int, name string, sampleMS, file int, guid, handle any, kind int, reads, readMS, writes, writeMS int64,
) *ioRows {
	r.files.AddRow(database, file, guid, kind)
	r.io.AddRow(database, name, sampleMS, file, handle, reads, readMS, writes, writeMS)
	return r
}

func expectDatabaseIO(mock sqlmock.Sqlmock, rows *ioRows) {
	mock.ExpectQuery(queryDatabaseFiles).WillReturnRows(rows.files)
	mock.ExpectQuery(queryDatabaseIO).WillReturnRows(rows.io)
}

func appIORows(ms int, dr, drMS, dw, dwMS, lr, lrMS, lw, lwMS int64) *ioRows {
	return databaseIORows().
		AddRow(5, "AppDB", ms, 1, "data", "a", 0, dr, drMS, dw, dwMS).
		AddRow(5, "AppDB", ms, 2, "log", "b", 1, lr, lrMS, lw, lwMS)
}

func expectLocks(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryLocksByResource).
		WillReturnRows(sqlmock.NewRows([]string{"resource", "count"}).AddRow("OBJECT", 32))
}

func expectWaits(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryWaitStats).
		WillReturnRows(sqlmock.NewRows([]string{"type", "total", "resource", "signal", "max", "tasks"}).
			AddRow("PAGEIOLATCH_SH", 700, 600, 100, 14, 500))
}

// expectOptional covers the optional reads available on a standalone instance.
func expectOptional(mock sqlmock.Sqlmock) {
	expectLoad(mock)
	expectTempdb(mock)
	now := serverStart.Add(100 * time.Hour)

	expectBackupAccess(mock, 1)
	mock.ExpectQuery(queryBackups).WillReturnRows(backupRows().
		AddRow(5, "AppDB", "app", serverStart, true, now, now, 7,
			now.Add(-70*time.Second), now.Add(-50*time.Second), now.Add(-30*time.Second)))
}

func expectTempdb(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryTempdbSpace).
		WillReturnRows(sqlmock.NewRows([]string{"user", "internal", "version", "mixed", "free"}).
			AddRow(8192, 16384, 24576, 32768, 40960))
}

func expectBackupAccess(mock sqlmock.Sqlmock, history int) {
	mock.ExpectQuery(queryBackupAccess).WillReturnRows(sqlmock.NewRows([]string{"history"}).AddRow(history))
}

func backupRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "name", "guid", "created", "has_log_backups", "local_time", "utc_time",
		"last_id", "full_utc", "differential_utc", "log_utc",
	})
}

func schedulerRows() *sqlmock.Rows {
	return sqlmock.NewRows(
		[]string{"user", "kernel", "runnable", "busiest", "queued", "active", "limit", "server_start"},
	)
}

func expectLoad(mock sqlmock.Sqlmock) {
	expectSessionActivity(mock, sessionActivityRows().
		request(51, "").
		blocked(52, 51, 62500, "LCK_M_S").
		blocked(53, 52, 900, "LCK_M_S"))
	mock.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().AddRow(9100, 1200, 6, 4, 11, 95, 576, serverStart))
}

// sessionActivity is what the sessions do, as the results of the batch that reads it. Session 9 is a system session.
type sessionActivity struct {
	requests, tasks, workers *sqlmock.Rows
	parallel                 int
}

func sessionActivityRows() *sessionActivity {
	return &sessionActivity{
		requests: sqlmock.NewRows([]string{"session", "blocker", "wait_ms", "wait_type"}),
		tasks:    sqlmock.NewRows([]string{"worker", "task", "session", "request"}),
		workers:  sqlmock.NewRows([]string{"worker", "task", "wait_ms", "wait_type"}),
	}
}

func (a *sessionActivity) request(session int, waitType string) *sessionActivity {
	return a.blocked(session, 0, 0, waitType)
}

func (a *sessionActivity) blocked(session, blocker, waitMS int, waitType string) *sessionActivity {
	a.requests.AddRow(session, blocker, waitMS, waitType)
	return a
}

// worker adds a worker of a parallel query.
func (a *sessionActivity) worker(session, waitMS int, waitType string) *sessionActivity {
	a.parallel++
	a.tasks.AddRow([]byte{1, byte(a.parallel)}, []byte{2, byte(a.parallel)}, session, 0)
	a.workers.AddRow([]byte{1, byte(a.parallel)}, []byte{2, byte(a.parallel)}, waitMS, waitType)
	return a
}

func expectSessionActivity(mock sqlmock.Sqlmock, a *sessionActivity) {
	results := []*sqlmock.Rows{sqlmock.NewRows([]string{"session"}).AddRow(9), a.requests, a.tasks}
	if a.parallel > 0 {
		results = append(results, a.workers)
	}
	mock.ExpectQuery(mssqlfunc.QuerySessionActivity).WillReturnRows(results...)
}

func jobRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"id", "name", "enabled"}) }

func historyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "run_status", "duration", "age", "failed_step"})
}

func activityRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"id", "runtime"}) }

// expectJobInventory covers a login that can read every job table.
func expectJobInventory(mock sqlmock.Sqlmock) *sqlmock.ExpectedQuery {
	expectJobAccess(mock, 1, 1, 1)
	return mock.ExpectQuery(queryJobs)
}

func expectJobAccess(mock sqlmock.Sqlmock, jobs, history, activity int) {
	mock.ExpectQuery(queryJobAccess).WillReturnRows(
		sqlmock.NewRows([]string{"jobs", "history", "activity"}).AddRow(jobs, history, activity))
}

func expectReplicationAccess(mock sqlmock.Sqlmock, publications, subscriptions int) {
	mock.ExpectQuery(queryReplicationAccess).WillReturnRows(
		sqlmock.NewRows([]string{"publications", "subscriptions"}).AddRow(publications, subscriptions))
}

func expectReplication(mock sqlmock.Sqlmock) {
	expectReplicationAccess(mock, 1, 1)
	mock.ExpectQuery(queryReplicationStatus).
		WillReturnRows(publicationRows().AddRow("AppDB", "Pub", 3, 69, 55, 2, 10, 4))
	mock.ExpectQuery(querySubscriptionCount).
		WillReturnRows(sqlmock.NewRows([]string{"database", "publication", "total"}).AddRow("AppDB", "Pub", 11))
}

func publicationRows() *sqlmock.Rows {
	return sqlmock.NewRows(
		[]string{"database", "publication", "status", "warning", "worst", "best", "average", "agents"})
}

// availabilityGroupQueries has the answers of the parts of availability groups.
var availabilityGroupQueries = map[string]func(sqlmock.Sqlmock){
	"availability groups": func(m sqlmock.Sqlmock) {
		m.ExpectQuery(queryAGHealth).WillReturnRows(agHealthRows().AddRow("TestAG", 2, 1, -1))
		m.ExpectQuery(queryAGReplicas).
			WillReturnRows(agReplicaRows().AddRow("TestAG", "Node1", "synchronous_commit", "automatic", 1, 1, 2))
		m.ExpectQuery(queryAGDatabases2016).
			WillReturnRows(agDatabaseRows().AddRow("TestAG", "Node1", "AppDB", 2, 0, 1024, 2048, 512, 4096, 82, 5))
	},
	"AG cluster": func(m sqlmock.Sqlmock) {
		m.ExpectQuery(queryAGCluster).WillReturnRows(sqlmock.NewRows([]string{"quorum"}).AddRow(1))
	},
	"AG cluster members": func(m sqlmock.Sqlmock) {
		m.ExpectQuery(queryAGClusterMembers).WillReturnRows(clusterMemberRows().AddRow("Node1", 1, 2))
	},
	"AG failover readiness": func(m sqlmock.Sqlmock) {
		m.ExpectQuery(queryAGFailoverReadiness).
			WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "database", "ready", "joined"}).
				AddRow("TestAG", "Node1", "AppDB", 1, 0))
	},
	"AG page repair": func(m sqlmock.Sqlmock) {
		m.ExpectQuery(queryAGPageRepair).WillReturnRows(pageRepairRows().AddRow("AppDB", 22, 6))
	},
	"AG threads": func(m sqlmock.Sqlmock) {
		m.ExpectQuery(queryAGThreads).
			WillReturnRows(sqlmock.NewRows([]string{"ag", "capture", "redo", "parallel"}).AddRow("TestAG", 41, 42, 43))
	},
}

func expectAvailabilityGroup(mock sqlmock.Sqlmock) {
	for _, expect := range availabilityGroupQueries {
		expect(mock)
	}
}

func agHealthRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"ag", "health", "primary", "secondary"})
}

func agReplicaRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"ag", "replica", "availability", "failover", "role", "connected", "health"})
}

func agDatabaseRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"ag", "replica", "database", "sync", "suspended",
		"send_queue", "send_rate", "redo_queue", "redo_rate", "filestream", "lag",
	})
}

func clusterMemberRows() *sqlmock.Rows { return sqlmock.NewRows([]string{"member", "state", "votes"}) }

func pageRepairRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"database", "successful", "failed"})
}

// Read back the emitted SET lines. Every chart must have one update at the poll's sample time.
func chartSamples(t *testing.T, plan chartengine.Plan, sec int64) map[string]string {
	t.Helper()
	var buf bytes.Buffer
	env := chartemit.EmitEnv{
		TypeID:      "test",
		UpdateEvery: 10,
		CollectedAt: netdataapi.NewSampleTime(time.Unix(sec, 123456000)),
	}
	require.NoError(t, chartemit.ApplyPlan(netdataapi.New(&buf), plan, env))
	require.NotContains(t, buf.String(), metrix.MeasureSetFieldLabel)
	frames := map[string]string{}
	for _, section := range strings.Split(buf.String(), "BEGIN 'test.mssql_")[1:] {
		id, values, ok := strings.Cut(section, "'\n")
		require.True(t, ok)
		data, _, ok := strings.Cut(values, fmt.Sprintf("END %d 123456 1\n", sec))
		require.True(t, ok, id)
		require.NotContains(t, frames, id)
		frames[id] = data
	}
	return frames
}
