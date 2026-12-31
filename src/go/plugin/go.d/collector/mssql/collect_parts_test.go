// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// partFixture is the full answer of a server to one part, and a chart that shows it.
type partFixture struct {
	first  string // the first query of the part
	expect func(sqlmock.Sqlmock)
	chart  string
	gap    bool // the chart shows a gap without the part, otherwise it has no update
}

func partFixtures() map[string]partFixture {
	answer := func(query string, rows func() *sqlmock.Rows) func(sqlmock.Sqlmock) {
		return func(m sqlmock.Sqlmock) { m.ExpectQuery(query).WillReturnRows(rows()) }
	}
	now := serverStart.Add(100 * time.Hour)
	return map[string]partFixture{
		"database status": {
			first: queryDatabaseStatus,
			expect: answer(queryDatabaseStatus, func() *sqlmock.Rows {
				return databaseStatusRows().AddRow(5, "AppDB", 0, false)
			}),
			chart: "database_state_AppDB",
		},
		"performance counters": {
			first:  queryPerformanceCounters,
			expect: answer(queryPerformanceCounters, allCounterRows),
			chart:  "memory_pending_grants",
			gap:    true,
		},
		"database size": {
			first: queryDatabaseSize,
			expect: answer(queryDatabaseSize, func() *sqlmock.Rows {
				return sqlmock.NewRows([]string{"database", "size"}).AddRow("AppDB", 9000)
			}),
			chart: "database_data_file_size_AppDB",
		},
		"process memory": {
			first:  queryProcessMemory,
			expect: answer(queryProcessMemory, processMemoryRows),
			chart:  "process_memory_utilization",
			gap:    true,
		},
		"OS memory": {
			first:  queryOSMemory,
			expect: answer(queryOSMemory, osMemoryRows),
			chart:  "os_memory",
			gap:    true,
		},
		"schedulers": {
			first: querySchedulers,
			expect: answer(querySchedulers, func() *sqlmock.Rows {
				return schedulerRows().AddRow(9100, 1200, 6, 4, 11, 95, 576, serverStart)
			}),
			chart: "worker_threads",
			gap:   true,
		},
		"tempdb space": {
			first:  queryTempdbSpace,
			expect: expectTempdb,
			chart:  "tempdb_space",
			gap:    true,
		},
		"session activity": {
			first:  mssqlfunc.QuerySessionActivity,
			expect: func(m sqlmock.Sqlmock) { expectSessionActivity(m, sessionActivityRows().request(51, "")) },
			chart:  "longest_block_duration",
			gap:    true,
		},
		"oldest transaction": {
			first:  mssqlfunc.QueryOldestTransaction,
			expect: func(m sqlmock.Sqlmock) { expectOldestTransaction(m, 725) },
			chart:  "oldest_transaction_age",
			gap:    true,
		},
		"database IO": {
			first: queryDatabaseFiles,
			expect: func(m sqlmock.Sqlmock) {
				expectDatabaseIO(m, appIORows(11000, 100, 15, 200, 18, 10, 10, 40, 12))
			},
			chart: "database_io_stall_AppDB",
		},
		"wait stats": {
			first:  queryWaitStats,
			expect: expectWaits,
			chart:  "wait_total_time_PAGEIOLATCH_SH",
		},
		"SQL Server Agent jobs": {
			first: queryJobAccess,
			expect: func(m sqlmock.Sqlmock) {
				expectJobInventory(m).WillReturnRows(jobRows().AddRow("j", "nightly", 0))
			},
			chart: "job_status_nightly",
			gap:   true,
		},
		"replication": {
			first:  queryReplicationAccess,
			expect: expectReplication,
			chart:  "replication_latency_AppDB_Pub",
		},
		"availability groups": {
			first:  queryAGHealth,
			expect: availabilityGroupQueries["availability groups"],
			chart:  "ag_sync_health_TestAG",
		},
		"AG cluster": {
			first:  queryAGCluster,
			expect: availabilityGroupQueries["AG cluster"],
			chart:  "ag_cluster_quorum_state",
		},
		"AG cluster members": {
			first:  queryAGClusterMembers,
			expect: availabilityGroupQueries["AG cluster members"],
			chart:  "ag_cluster_member_state_Node1",
		},
		"AG failover readiness": {
			first:  queryAGFailoverReadiness,
			expect: availabilityGroupQueries["AG failover readiness"],
			chart:  "ag_db_failover_readiness_TestAG_Node1_AppDB",
		},
		"AG page repair": {
			first:  queryAGPageRepair,
			expect: availabilityGroupQueries["AG page repair"],
			chart:  "ag_page_repair_AppDB",
		},
		"AG threads": {
			first:  queryAGThreads,
			expect: availabilityGroupQueries["AG threads"],
			chart:  "ag_threads_TestAG",
		},
		"backup history": {
			first: queryBackupAccess,
			expect: func(m sqlmock.Sqlmock) {
				expectBackupAccess(m, 1)
				m.ExpectQuery(queryBackups).WillReturnRows(backupRows().
					AddRow(5, "AppDB", "app", serverStart, true, now, now, 7, now, now, now))
			},
			chart: "database_time_without_backup_AppDB",
			gap:   true,
		},
		"locks by resource": {
			first:  queryLocksByResource,
			expect: expectLocks,
			chart:  "locks_by_resource_OBJECT",
			gap:    true,
		},
	}
}

// Whatever part fails, the cycle publishes the others, and no chart is removed. After a timeout or a network error the
// connection is gone. Then the parts after the failed one are missing once, and the next cycle reads them first.
func TestCollector_FailedPart(t *testing.T) {
	failures := map[string]struct {
		fail     func(*sqlmock.ExpectedQuery)
		connLost bool
	}{
		"error": {fail: func(q *sqlmock.ExpectedQuery) { q.WillReturnError(errors.New("denied")) }},
		"timeout": {
			fail:     func(q *sqlmock.ExpectedQuery) { q.WillDelayFor(time.Minute).WillReturnRows(sqlmock.NewRows(nil)) },
			connLost: true,
		},
		"network error": {
			fail:     func(q *sqlmock.ExpectedQuery) { q.WillReturnError(io.ErrUnexpectedEOF) },
			connLost: true,
		},
	}
	for failure, test := range failures {
		for i, failed := range New().parts {
			t.Run(failure+" "+failed.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					var log bytes.Buffer
					c, m := mockCollector(t)
					c.Logger = logger.NewWithWriter(&log)
					engine := collecttest.NewChartEngine(t, c)
					fixtures := partFixtures()
					names := make([]string, len(c.parts))
					for i, p := range c.parts {
						require.Contains(t, fixtures, p.name)
						names[i] = p.name
					}

					now := int64(0)
					// cycle answers the named parts and fails the failing one, when it has one.
					cycle := func(answered []string, failing string) {
						t.Helper()
						expectSessions(m, agReplica)
						missing := make(map[string]bool, len(names))
						for _, name := range names {
							missing[name] = true
						}
						for _, name := range answered {
							if name != failing {
								delete(missing, name)
								fixtures[name].expect(m)
							}
						}
						if failing != "" {
							test.fail(m.ExpectQuery(fixtures[failing].first))
						}
						plan := collecttest.CollectPlan(t, c, engine)
						require.NoError(t, m.ExpectationsWereMet())
						assert.Empty(t, removedCharts(plan))
						now += 10
						charts := chartSamples(t, plan, now)
						assert.Contains(t, charts["user_connections"], "= 15\n")
						for name, p := range fixtures {
							switch {
							case !missing[name]:
								require.Contains(t, charts, p.chart, name)
								assert.NotContains(t, charts[p.chart], "= \n", name)
							case p.gap:
								require.Contains(t, charts, p.chart, name)
								assert.Equal(
									t,
									strings.Count(charts[p.chart], "SET "),
									strings.Count(charts[p.chart], "= \n"),
									name,
								)
							default:
								assert.NotContains(t, charts, p.chart, name)
							}
						}
						// The pauses of the locks and the backups would hide the order of the queries.
						c.currentLocksRetryAt, c.backups.retryAt = time.Time{}, time.Time{}
					}

					cycle(names, "")
					if test.connLost {
						cycle(names[:i], failed.name)
						skipped := strings.Join(names[i+1:], ", ")
						assert.Equal(
							t,
							skipped != "",
							strings.Contains(log.String(), "not read: "+skipped),
							log.String(),
						)
					}
					for range 2 {
						cycle(names, failed.name)
					}
					cycle(names, "")
				})
			})
		}
	}
}

// The history of the jobs can be too large to read in time. The other job metrics must not depend on it, and the timeout
// must not go unnoticed, because it takes most of every cycle.
func TestCollector_SlowJobHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var log bytes.Buffer
		c, m := mockCollector(t)
		c.Logger = logger.NewWithWriter(&log)
		onlyParts(t, c, "tempdb space", "SQL Server Agent jobs", "AG cluster") // the server has no availability groups
		engine := collecttest.NewChartEngine(t, c)
		for i := range int64(3) {
			expectSessions(m, standalone)
			expectTempdb(m)
			expectJobInventory(m).WillReturnRows(jobRows().AddRow("J1", "nightly", 1))
			m.ExpectQuery(queryJobCurrentExecutions).WillReturnRows(activityRows().AddRow("J1", 33))
			m.ExpectQuery(queryJobLastExecutions).WillDelayFor(time.Minute).WillReturnRows(historyRows())
			charts := chartSamples(t, collecttest.CollectPlan(t, c, engine), 10*(i+1))
			require.NoError(t, m.ExpectationsWereMet())
			assert.Equal(t, "SET 'duration' = 33\n", charts["job_current_execution_time_nightly"])
		}
		assert.Equal(t, 1, strings.Count(log.String(), "job last executions query failed"), log.String())
		assert.NotContains(t, log.String(), "partial collection")
	})
}

// After a switch to another server, the names of the databases of the old one mean nothing.
func TestCollector_DatabasesOfAnotherServer(t *testing.T) {
	c, m := mockCollector(t)
	onlyParts(t, c, "database status", "performance counters")
	hasLogSize := func() bool {
		_, ok := c.MetricStore().Read().Value("database_log_percent_used", metrix.Labels{"database": "AppDB"})
		return ok
	}
	expectSessions(m, standalone)
	m.ExpectQuery(queryDatabaseStatus).WillReturnRows(databaseStatusRows().AddRow(5, "AppDB", 0, false))
	m.ExpectQuery(queryPerformanceCounters).WillReturnRows(allCounterRows())
	require.NoError(t, collectCycle(t, c, t.Context()))
	require.True(t, hasLogSize())

	expectSessions(m, sqlServer{version: "16.0", started: serverStart.Add(time.Hour)})
	m.ExpectQuery(queryDatabaseStatus).WillReturnError(errors.New("denied"))
	m.ExpectQuery(queryPerformanceCounters).WillReturnRows(allCounterRows())
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.False(t, hasLogSize())
}

// Half of a result must not look like a complete one.
func TestCollector_InterruptedResults(t *testing.T) {
	interrupted := errors.New("connection reset")
	// Every result loses the connection at its second row.
	tests := map[string]func(sqlmock.Sqlmock){
		"database status": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(queryDatabaseStatus).WillReturnRows(databaseStatusRows().
				AddRow(5, "AppDB", 0, false).AddRow(6, "Other", 0, false).RowError(1, interrupted))
		},
		"database size": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(queryDatabaseSize).WillReturnRows(sqlmock.NewRows([]string{"database", "size"}).
				AddRow("AppDB", 9000).AddRow("Other", 1).RowError(1, interrupted))
		},
		"database IO": func(m sqlmock.Sqlmock) {
			rows := appIORows(11000, 100, 15, 200, 18, 10, 10, 40, 12)
			rows.io.RowError(1, interrupted)
			expectDatabaseIO(m, rows)
		},
		"session activity": func(m sqlmock.Sqlmock) {
			rows := sessionActivityRows().blocked(51, 52, 1000, "LCK_M_S").worker(51, 0, "").worker(51, 0, "")
			rows.workers.RowError(1, interrupted)
			expectSessionActivity(m, rows)
		},
		"wait stats": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(queryWaitStats).WillReturnRows(
				sqlmock.NewRows([]string{"type", "total", "resource", "signal", "max", "tasks"}).
					AddRow("PAGEIOLATCH_SH", 700, 600, 100, 14, 500).
					AddRow("LCK_M_X", 1, 1, 1, 1, 1).RowError(1, interrupted))
		},
		"availability groups": func(m sqlmock.Sqlmock) {
			m.ExpectQuery(queryAGHealth).WillReturnRows(agHealthRows().
				AddRow("TestAG", 2, 1, -1).AddRow("Other", 2, 1, -1).RowError(1, interrupted))
		},
	}
	for name, interrupt := range tests {
		t.Run(name, func(t *testing.T) {
			c, m := mockCollector(t)
			onlyParts(t, c, name)
			c.userDatabases = map[string]bool{"Known": true}
			c.serverStart = serverStart
			expectSessions(m, agReplica)
			interrupt(m)

			require.NoError(t, collectCycle(t, c, t.Context()))

			for _, metric := range []string{
				"database_state", "database_data_file_size", "database_io_stall_read", "wait_total_ms", "ag_sync_health_status",
				"blocked", "active_sessions",
			} {
				_, ok := c.MetricStore().Read().MetricMeta(metric)
				assert.False(t, ok, metric)
			}
			assert.Equal(t, map[string]bool{"Known": true}, c.userDatabases)
		})
	}
}

// A cycle must not leave the only connection of the pool reserved, whatever its result.
func TestCollector_ConnectionIsReturned(t *testing.T) {
	c, m := mockCollector(t)
	onlyParts(t, c, "tempdb space")
	check := func(want error, err error) {
		t.Helper()
		require.ErrorIs(t, err, want)
		assert.Zero(t, c.db.Stats().InUse)
		assert.Nil(t, c.conn)
	}
	denied := errors.New("denied")

	m.ExpectQuery(queryServerInfo).WillReturnError(denied)
	check(denied, c.Check(t.Context()))
	m.ExpectQuery(querySessions).WillReturnError(denied)
	check(denied, collectCycle(t, c, t.Context()))
	expectSessions(m, standalone)
	m.ExpectQuery(queryTempdbSpace).WillReturnError(sql.ErrNoRows)
	check(nil, collectCycle(t, c, t.Context()))
	expectSessions(m, standalone)
	expectTempdb(m)
	check(nil, collectCycle(t, c, t.Context()))
}
