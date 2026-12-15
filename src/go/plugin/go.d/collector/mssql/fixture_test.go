// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

func mockCollector(t testing.TB) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherEqual))
	require.NoError(t, err)
	c.db = db
	t.Cleanup(func() {
		mock.ExpectClose()
		c.Cleanup(t.Context())
		require.NoError(t, mock.ExpectationsWereMet())
	})
	return c, mock
}

func expectServer(mock sqlmock.Sqlmock, version string, hadr int) {
	mock.ExpectQuery(queryVersion).WillReturnRows(sqlmock.NewRows([]string{"version", "edition"}).AddRow(version, 3))
	mock.ExpectQuery(queryHadrEnabled).WillReturnRows(sqlmock.NewRows([]string{"enabled"}).AddRow(hadr))
}

// Cover every query using distinct values so swapped columns or instruments are observable.
func expectInstance(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryUserConnections).WillReturnRows(sqlmock.NewRows([]string{"user", "system"}).AddRow(15, 26))
	mock.ExpectQuery(queryBlockedProcesses).WillReturnRows(sqlmock.NewRows([]string{"blocked"}).AddRow(4))
	mock.ExpectQuery(queryBatchRequests).WillReturnRows(sqlmock.NewRows([]string{"requests"}).AddRow(502))
	mock.ExpectQuery(queryCompilations).WillReturnRows(sqlmock.NewRows([]string{"counter", "value"}).
		AddRow("SQL Compilations/sec", 20).AddRow("SQL Re-Compilations/sec", 9).
		AddRow("Auto-Param Attempts/sec", 15).AddRow("Safe Auto-Params/sec", 12).AddRow("Failed Auto-Params/sec", 3))
	mock.ExpectQuery(querySQLErrors).WillReturnRows(sqlmock.NewRows([]string{"errors"}).AddRow(52))
	mock.ExpectQuery(queryBufferManager).WillReturnRows(sqlmock.NewRows([]string{"counter", "value"}).
		AddRow("Page reads/sec", 15).AddRow("Page writes/sec", 22).
		AddRow("Buffer cache hit ratio", 43).AddRow("Buffer cache hit ratio base", 50).
		AddRow("Checkpoint pages/sec", 25).AddRow("Page life expectancy", 333).
		AddRow("Lazy writes/sec", 17).AddRow("Page lookups/sec", 222))
	mock.ExpectQuery(queryMemoryManager).WillReturnRows(sqlmock.NewRows([]string{"counter", "value"}).
		AddRow("Total Server Memory (KB)", 1024).AddRow("Connection Memory (KB)", 78).
		AddRow("Memory Grants Pending", 5).AddRow("External benefit of memory", 7))
	mock.ExpectQuery(queryAccessMethods).WillReturnRows(sqlmock.NewRows([]string{"splits"}).AddRow(161))
	mock.ExpectQuery(queryProcessMemory).
		WillReturnRows(sqlmock.NewRows([]string{"resident", "virtual", "utilization", "faults"}).AddRow(352, 440, 80, 4000))
	mock.ExpectQuery(queryOSMemory).
		WillReturnRows(sqlmock.NewRows([]string{"used", "available", "page_used", "page_available"}).AddRow(765, 235, 510, 490))
}

func expectDatabases(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryDatabaseCounters).WillReturnRows(sqlmock.NewRows([]string{"database", "counter", "value"}).
		AddRow("AppDB", "Active Transactions", 13).AddRow("AppDB", "Transactions/sec", 241).
		AddRow("AppDB", "Write Transactions/sec", 84).AddRow("AppDB", "Backup/Restore Throughput/sec", 555).
		AddRow("AppDB", "Log Bytes Flushed/sec", 290).AddRow("AppDB", "Log Flushes/sec", 7))
	mock.ExpectQuery(queryDatabaseLocks).WillReturnRows(sqlmock.NewRows([]string{"resource", "counter", "value"}).
		AddRow("OBJECT", "Number of Deadlocks/sec", 9).AddRow("OBJECT", "Lock Waits/sec", 20).
		AddRow("OBJECT", "Lock Timeouts/sec", 8).AddRow("OBJECT", "Lock Requests/sec", 301))
	mock.ExpectQuery(queryDatabaseSize).
		WillReturnRows(sqlmock.NewRows([]string{"database", "size"}).AddRow("AppDB", 9000))
	mock.ExpectQuery(queryDatabaseStatus).WillReturnRows(sqlmock.NewRows([]string{"database", "state", "read_only"}).
		AddRow("AppDB", 0, false).AddRow("model_hidden", 1, true))
	mock.ExpectQuery(queryIOStall).
		WillReturnRows(sqlmock.NewRows([]string{"database", "read", "write", "total"}).AddRow("AppDB", 25, 30, 55))
	mock.ExpectQuery(queryLogGrowths).
		WillReturnRows(sqlmock.NewRows([]string{"database", "growths"}).AddRow("AppDB", 94))
	mock.ExpectQuery(queryDatabaseLogCounters).WillReturnRows(sqlmock.NewRows([]string{"database", "counter", "value"}).
		AddRow("AppDB", "Log Shrinks", 2).AddRow("AppDB", "Log File(s) Used Size (KB)", 257).
		AddRow("AppDB", "Log Truncations", 3).AddRow("AppDB", "Log File(s) Size (KB)", 1024))
	mock.ExpectQuery(queryLocksByResource).
		WillReturnRows(sqlmock.NewRows([]string{"resource", "count"}).AddRow("OBJECT", 32))
	mock.ExpectQuery(queryWaitStats).
		WillReturnRows(sqlmock.NewRows([]string{"type", "total", "resource", "signal", "max", "tasks"}).
			AddRow("PAGEIOLATCH_SH", 700, 600, 100, 14, 500))
}

func expectReplication(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryReplicationStatus).
		WillReturnRows(sqlmock.NewRows([]string{"database", "publication", "status", "warning", "worst", "best", "average", "agents"}).
			AddRow("AppDB", "Pub", 3, 69, 55, 2, 10, 4))
	mock.ExpectQuery(querySubscriptionCount).
		WillReturnRows(sqlmock.NewRows([]string{"database", "publication", "total"}).AddRow("AppDB", "Pub", 11))
}

func expectAvailabilityGroup(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(queryAGHealth).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "health", "primary", "secondary"}).AddRow("TestAG", 2, 1, -1))
	mock.ExpectQuery(queryAGReplicaStates).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "availability", "failover", "role", "connected", "health"}).
			AddRow("TestAG", "Node1", "synchronous_commit", "automatic", 1, 1, 2))
	mock.ExpectQuery(queryAGDatabaseReplicas16).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "database", "sync", "suspended", "send_queue", "send_rate", "redo_queue", "redo_rate", "filestream", "lag"}).
			AddRow("TestAG", "Node1", "AppDB", 2, 0, 1024, 2048, 512, 4096, 82, 5))
	mock.ExpectQuery(queryAGCluster).WillReturnRows(sqlmock.NewRows([]string{"quorum"}).AddRow(1))
	mock.ExpectQuery(queryAGClusterMembers).
		WillReturnRows(sqlmock.NewRows([]string{"member", "state", "votes"}).AddRow("Node1", 1, 2))
	mock.ExpectQuery(queryAGFailoverReadiness).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "replica", "database", "ready", "joined"}).AddRow("TestAG", "Node1", "AppDB", 1, 0))
	mock.ExpectQuery(queryAGAutoPageRepair).
		WillReturnRows(sqlmock.NewRows([]string{"database", "successful", "failed"}).AddRow("AppDB", 22, 6))
	mock.ExpectQuery(queryAGThreads).
		WillReturnRows(sqlmock.NewRows([]string{"ag", "capture", "redo", "parallel"}).AddRow("TestAG", 41, 42, 43))
}

func expectAllMetrics(mock sqlmock.Sqlmock) {
	expectInstance(mock)
	expectDatabases(mock)
	mock.ExpectQuery(queryJobs).
		WillReturnRows(sqlmock.NewRows([]string{"id", "name", "enabled"}).AddRow("J1", "nightly", 1))
	mock.ExpectQuery(queryJobLastExecutions).
		WillReturnRows(sqlmock.NewRows([]string{"id", "run_status", "duration", "age", "failed_step"}).AddRow("j1", 1, 56, 107, 1))
	mock.ExpectQuery(queryJobCurrentExecutions).
		WillReturnRows(sqlmock.NewRows([]string{"id", "runtime"}).AddRow("J1", 25))
	expectReplication(mock)
	expectAvailabilityGroup(mock)
}
