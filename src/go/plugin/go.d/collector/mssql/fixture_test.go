// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/stretchr/testify/require"
)

// mockCollector returns a collector whose metrics pool is a mock that expects queries in order.
func mockCollector(t testing.TB) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	db, mock := newStrictMock(t)
	c.db = db
	t.Cleanup(func() {
		mock.ExpectClose()
		c.Cleanup(t.Context())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	return c, mock
}

// strictMock fails the test when a query is not the expected one. The collector goes on without the metrics of an
// optional query that fails, so that the error of the mock alone would stay unnoticed.
type strictMock struct {
	mockConn
	t       testing.TB
	matched bool // the current query is the expected one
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
	m.mockConn = mock.(mockConn)
	return sql.OpenDB(m), mock
}

func (m *strictMock) Connect(context.Context) (driver.Conn, error) { return m, nil }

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

// The fixtures below return every column with a distinct value, so that swapped columns or
// instruments are observable.

func expectHadrEnabled(mock sqlmock.Sqlmock, hadr int) {
	mock.ExpectQuery(queryHadrEnabled).WillReturnRows(sqlmock.NewRows([]string{"enabled"}).AddRow(hadr))
}

func sessionRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"server_start", "user", "system", "version", "edition"})
}

func expectAllMetrics(mock sqlmock.Sqlmock) {
	expectRequired(mock)
	expectOptional(mock)
	expectJobInventory(mock).WillReturnRows(jobRows().AddRow("J1", "nightly", 1))
	mock.ExpectQuery(queryJobLastExecutions).WillReturnRows(historyRows().AddRow("j1", 1, 56, 107, 1))
	mock.ExpectQuery(queryJobCurrentExecutions).WillReturnRows(activityRows().AddRow("J1", 25))
	expectReplication(mock)
	expectAvailabilityGroup(mock)
}

// expectRequired covers the areas that fail the cycle when they are unavailable.
func expectRequired(mock sqlmock.Sqlmock) { expectRequiredOn(mock, "16.0") }

func expectRequiredOn(mock sqlmock.Sqlmock, version string) {
	expectInstance(mock, version)
	expectDatabases(mock)
	mock.ExpectQuery(queryDatabaseIO).WillReturnRows(appIORows(11000, 100, 15, 200, 18, 10, 10, 40, 12))
	expectLocks(mock)
	expectWaits(mock)
}

func expectInstance(mock sqlmock.Sqlmock, version string) {
	expectInstanceStarted(mock, version, serverStart)
}

func expectInstanceStarted(mock sqlmock.Sqlmock, version string, started time.Time) {
	server := serverInfo{
		majorVersion: parseMajorVersion(version),
	}.forDiagnostics()
	mock.ExpectQuery(querySessions).WillReturnRows(sessionRows().AddRow(started, 15, 26, version, 3))
	mock.ExpectQuery(mssqlfunc.QueryBlockedSessions).
		WillReturnRows(sqlmock.NewRows([]string{"blocked", "wait_ms"}).AddRow(4, 62500))
	mock.ExpectQuery(server.OldestTransactionQuery()).
		WillReturnRows(sqlmock.NewRows([]string{"age"}).AddRow(725))
	mock.ExpectQuery(queryBatchRequests).WillReturnRows(sqlmock.NewRows([]string{"requests"}).AddRow(502))
	mock.ExpectQuery(queryCompilations).WillReturnRows(sqlmock.NewRows([]string{"counter", "value"}).
		AddRow("SQL Compilations/sec", 20).
		AddRow("SQL Re-Compilations/sec", 9).
		AddRow("Auto-Param Attempts/sec", 15).
		AddRow("Safe Auto-Params/sec", 12).
		AddRow("Failed Auto-Params/sec", 3))
	mock.ExpectQuery(querySQLErrors).WillReturnRows(sqlmock.NewRows([]string{"errors"}).AddRow(52))
	mock.ExpectQuery(queryBufferManager).WillReturnRows(sqlmock.NewRows([]string{"counter", "value"}).
		AddRow("Page reads/sec", 15).
		AddRow("Page writes/sec", 22).
		AddRow("Buffer cache hit ratio", 43).
		AddRow("Buffer cache hit ratio base", 50).
		AddRow("Checkpoint pages/sec", 25).
		AddRow("Page life expectancy", 333).
		AddRow("Lazy writes/sec", 17).
		AddRow("Page lookups/sec", 222))
	mock.ExpectQuery(queryMemoryManager).WillReturnRows(sqlmock.NewRows([]string{"counter", "value"}).
		AddRow("Total Server Memory (KB)", 1024).
		AddRow("Connection Memory (KB)", 78).
		AddRow("Memory Grants Pending", 5).
		AddRow("External benefit of memory", 7))
	mock.ExpectQuery(queryPageSplits).WillReturnRows(sqlmock.NewRows([]string{"splits"}).AddRow(161))
	mock.ExpectQuery(queryProcessMemory).
		WillReturnRows(sqlmock.NewRows([]string{"resident", "virtual", "utilization", "faults"}).
			AddRow(352, 440, 80, 4000))
	mock.ExpectQuery(queryOSMemory).
		WillReturnRows(sqlmock.NewRows([]string{"used", "available", "page_used", "page_available"}).
			AddRow(765, 235, 510, 490))
}

func expectDatabases(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryDatabaseCounters).WillReturnRows(sqlmock.NewRows([]string{"database", "counter", "value"}).
		AddRow("AppDB", "Active Transactions", 13).
		AddRow("AppDB", "Transactions/sec", 241).
		AddRow("AppDB", "Write Transactions/sec", 84).
		AddRow("AppDB", "Backup/Restore Throughput/sec", 555).
		AddRow("AppDB", "Log Bytes Flushed/sec", 290).
		AddRow("AppDB", "Log Flushes/sec", 7))
	mock.ExpectQuery(queryDatabaseSize).
		WillReturnRows(sqlmock.NewRows([]string{"database", "size"}).AddRow("AppDB", 9000))
	mock.ExpectQuery(queryDatabaseStatus).WillReturnRows(sqlmock.NewRows([]string{"database", "state", "read_only"}).
		AddRow("AppDB", 0, false).
		AddRow("model_hidden", 1, true))
	mock.ExpectQuery(queryDatabaseLogGrowths).
		WillReturnRows(sqlmock.NewRows([]string{"database", "growths"}).AddRow("AppDB", 94))
	mock.ExpectQuery(queryDatabaseLogCounters).WillReturnRows(sqlmock.NewRows([]string{"database", "counter", "value"}).
		AddRow("AppDB", "Log Shrinks", 2).
		AddRow("AppDB", "Log File(s) Used Size (KB)", 257).
		AddRow("AppDB", "Log Truncations", 3).
		AddRow("AppDB", "Log File(s) Size (KB)", 1024))
}

var serverStart = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func databaseIORows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "database", "sample_ms", "file_id", "guid", "handle", "type",
		"reads", "read_ms", "writes", "write_ms",
	})
}

func appIORows(ms, dr, drMS, dw, dwMS, lr, lrMS, lw, lwMS int64) *sqlmock.Rows {
	return databaseIORows().
		AddRow(5, "AppDB", ms, 1, "data", "a", 0, dr, drMS, dw, dwMS).
		AddRow(5, "AppDB", ms, 2, "log", "b", 1, lr, lrMS, lw, lwMS)
}

func expectLocks(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryLockStats).WillReturnRows(sqlmock.NewRows([]string{"resource", "counter", "value"}).
		AddRow("OBJECT", "Number of Deadlocks/sec", 9).
		AddRow("OBJECT", "Lock Waits/sec", 20).
		AddRow("OBJECT", "Lock Timeouts/sec", 8).
		AddRow("OBJECT", "Lock Requests/sec", 301))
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

	mock.ExpectQuery(queryBackups).WillReturnRows(backupRows().
		AddRow(5, "AppDB", "app", serverStart, true, now, now, 7,
			now.Add(-70*time.Second), now.Add(-50*time.Second), now.Add(-30*time.Second)))
}

func expectTempdb(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryTempdbSpace).
		WillReturnRows(sqlmock.NewRows([]string{"user", "internal", "version", "mixed", "free"}).
			AddRow(8192, 16384, 24576, 32768, 40960))
}

func backupRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "name", "guid", "created", "has_log_backups", "local_time", "utc_time",
		"last_id", "full_utc", "differential_utc", "log_utc",
	})
}

func schedulerRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"user", "kernel", "runnable", "queued", "active", "limit", "server_start"})
}

func expectLoad(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryActiveSessions).WillReturnRows(activeSessionRows().
		AddRow(51, true, "").
		AddRow(52, true, "LCK_M_S").
		AddRow(53, true, "LCK_M_S"))
	mock.ExpectQuery(querySchedulers).WillReturnRows(schedulerRows().AddRow(9100, 1200, 6, 11, 95, 576, serverStart))
}

func activeSessionRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "is_user", "wait_type"})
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

func expectAvailabilityGroup(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryAGHealth).WillReturnRows(agHealthRows().AddRow("TestAG", 2, 1, -1))
	mock.ExpectQuery(queryAGReplicas).
		WillReturnRows(agReplicaRows().AddRow("TestAG", "Node1", "synchronous_commit", "automatic", 1, 1, 2))
	mock.ExpectQuery(queryAGDatabases2016).
		WillReturnRows(agDatabaseRows().AddRow("TestAG", "Node1", "AppDB", 2, 0, 1024, 2048, 512, 4096, 82, 5))
	mock.ExpectQuery(queryAGCluster).WillReturnRows(sqlmock.NewRows([]string{"quorum"}).AddRow(1))
	mock.ExpectQuery(queryAGClusterMembers).WillReturnRows(clusterMemberRows().AddRow("Node1", 1, 2))
	mock.ExpectQuery(queryAGFailoverReadiness).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "database", "ready", "joined"}).
			AddRow("TestAG", "Node1", "AppDB", 1, 0))
	mock.ExpectQuery(queryAGPageRepair).WillReturnRows(pageRepairRows().AddRow("AppDB", 22, 6))
	mock.ExpectQuery(queryAGThreads).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "capture", "redo", "parallel"}).AddRow("TestAG", 41, 42, 43))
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
