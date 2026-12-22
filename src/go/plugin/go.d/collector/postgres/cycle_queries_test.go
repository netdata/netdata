// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/require"
)

// superuserStandbyCycles register, one function per collection cycle, the queries a superuser's collection sends to a
// PostgreSQL 14 standby with replication, in the order the collector issues them. The first cycle also reads the
// settings and runs the slow queries; each later cycle advances the counters by counterBumps once more. Statement
// queries are left to the caller.
var superuserStandbyCycles = []func(t *testing.T, m sqlmock.Sqlmock){
	func(t *testing.T, m sqlmock.Sqlmock) {
		expectFacts(t, m, standbyFacts)
		mockExpect(t, m, querySettingsMaxConnections(), dataVer140004SettingsMaxConnections)
		mockExpect(t, m, querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld)
		expectQueries(t, m, superuserCycleQueries(t, 140004, nil), nil, nil)
		mockExpect(t, m, queryBloat(false), dataVer140004Bloat)
		mockExpect(t, m, queryColumnNullStats(false), dataVer140004ColumnsStats)
	},
	func(t *testing.T, m sqlmock.Sqlmock) {
		expectFacts(t, m, standbyFacts)
		expectQueries(t, m, superuserCycleQueries(t, 140004, scaleBumps(counterBumps, 1)), nil, nil)
	},
	func(t *testing.T, m sqlmock.Sqlmock) {
		expectFacts(t, m, standbyFacts)
		expectQueries(t, m, superuserCycleQueries(t, 140004, scaleBumps(counterBumps, 2)), nil, nil)
	},
}

// mockQuery is a query a collection cycle sends and the rows it returns.
type mockQuery struct {
	query string
	rows  []byte
}

// primaryCycleQueries lists, in order, the queries a regular user's collection cycle sends to a PostgreSQL 14 primary.
// The first cycle also reads the settings and runs the slow queries.
func primaryCycleQueries(first bool) []mockQuery {
	qs := []mockQuery{factsQuery(serverFacts{version: 140004})}
	if first {
		qs = append(qs,
			mockQuery{querySettingsMaxConnections(), dataVer140004SettingsMaxConnections},
			mockQuery{querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld},
		)
	}
	qs = append(qs,
		mockQuery{queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections},
		mockQuery{queryServerConnectionsState(), dataVer140004ServerConnectionsState},
		mockQuery{queryCheckpoints(140004), dataVer140004Checkpoints},
		mockQuery{queryServerUptime(), dataVer140004ServerUptime},
		mockQuery{queryTXIDWraparound(), dataVer140004TXIDWraparound},
		mockQuery{queryWALWrites(140004), dataVer140004WALWrites},
		mockQuery{queryCatalogRelations(), dataVer140004CatalogRelations},
		mockQuery{queryAutovacuumWorkers(), dataVer140004AutovacuumWorkers},
		mockQuery{queryXactQueryRunningTime(), dataVer140004XactQueryRunningTime},
		mockQuery{queryActiveSessions(), dataVer140004ActiveSessions},

		mockQuery{queryReplicationStandbyAppDelta(140004), dataVer140004ReplStandbyAppDelta},
		mockQuery{queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag},

		mockQuery{queryDatabaseStats(), dataVer140004DatabaseStats},
		mockQuery{queryDatabaseSize(140004), dataVer140004DatabaseSize},
		mockQuery{queryDatabaseLocks(), dataVer140004DatabaseLocks},

		mockQuery{queryStatUserTables(false), dataVer140004StatUserTablesDBPostgres},
		mockQuery{queryStatIOUserTables(false), dataVer140004StatIOUserTablesDBPostgres},
		mockQuery{queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres},
	)
	if first {
		qs = append(qs,
			mockQuery{queryBloat(false), dataVer140004Bloat},
			mockQuery{queryColumnNullStats(false), dataVer140004ColumnsStats},
		)
	}
	return qs
}

// failAfterFirstRow, as a fail value of expectQueries, returns the query's first row and then the error.
type failAfterFirstRow struct{ err error }

func (f failAfterFirstRow) Error() string { return f.err.Error() }

// expectQueries expects the queries in order. A query in fail returns its error instead of rows; a query in skip
// must not be sent.
func expectQueries(t *testing.T, m sqlmock.Sqlmock, queries []mockQuery, fail map[string]error, skip map[string]bool) {
	t.Helper()
	for _, q := range queries {
		err, failed := fail[q.query]
		afterFirstRow, midResult := err.(failAfterFirstRow)
		switch {
		case skip[q.query]:
		case midResult:
			m.ExpectQuery(q.query).
				WillReturnRows(mustMockRows(t, q.rows).RowError(1, afterFirstRow.err)).
				RowsWillBeClosed()
		case failed:
			m.ExpectQuery(q.query).WillReturnError(err)
		default:
			mockExpect(t, m, q.query, q.rows)
		}
	}
}

// counterBumps advances counters after the first cycle so that delta-derived values (ratios) are non-zero, and fills
// values the first cycle lacks (autovacuum and autoanalyze ages, TOAST I/O) so their series appear. Keys: fixture name,
// row key (first column value), column increments. An empty fixture value is set to the increment.
var counterBumps = map[string]map[string]map[string]int64{
	"database_stats": {
		"postgres": {
			"xact_commit": 100, "xact_rollback": 3, "blks_read_bytes": 8192, "blks_hit_bytes": 81920,
			"tup_returned": 1000, "tup_fetched": 250, "tup_inserted": 10, "tup_updated": 20, "tup_deleted": 5,
			"temp_files": 2, "temp_bytes": 16384, "deadlocks": 1,
		},
	},
	"stat_user_tables": {
		"postgres": {
			"seq_scan": 3, "seq_tup_read": 300, "n_tup_upd": 100, "n_tup_hot_upd": 40, "n_tup_ins": 7,
			"last_autovacuum": 60, "last_autoanalyze": 30,
		},
	},
	"statio_user_tables": {
		"1003": {
			"heap_blks_read_bytes": 8192, "heap_blks_hit_bytes": 24576, "idx_blks_read_bytes": 8192,
			"idx_blks_hit_bytes": 8192, "toast_blks_read_bytes": 8192, "toast_blks_hit_bytes": 16384,
			"tidx_blks_read_bytes": 8192, "tidx_blks_hit_bytes": 8192,
		},
	},
}

func scaleBumps(bumps map[string]map[string]map[string]int64, n int64) map[string]map[string]map[string]int64 {
	out := make(map[string]map[string]map[string]int64, len(bumps))
	for fixture, rows := range bumps {
		out[fixture] = make(map[string]map[string]int64, len(rows))
		for row, cols := range rows {
			out[fixture][row] = make(map[string]int64, len(cols))
			for col, d := range cols {
				out[fixture][row][col] = d * n
			}
		}
	}
	return out
}

// superuserCycleQueries lists, in order, the queries a superuser's collection cycle sends to a PostgreSQL standby of
// the given version, after the server facts and settings; on a primary it sends all but the conflicts query. The rows
// come from the PostgreSQL 14 fixtures, with bumps applied.
func superuserCycleQueries(t *testing.T, version int, bumps map[string]map[string]map[string]int64) []mockQuery {
	return []mockQuery{
		{queryServerCurrentConnectionsUsed(), dataVer140004ServerCurrentConnections},
		{queryServerConnectionsState(), dataVer140004ServerConnectionsState},
		{queryCheckpoints(version), dataVer140004Checkpoints},
		{queryServerUptime(), dataVer140004ServerUptime},
		{queryTXIDWraparound(), dataVer140004TXIDWraparound},
		{queryWALWrites(version), dataVer140004WALWrites},
		{queryCatalogRelations(), dataVer140004CatalogRelations},
		{queryAutovacuumWorkers(), dataVer140004AutovacuumWorkers},
		{queryXactQueryRunningTime(), dataVer140004XactQueryRunningTime},
		{queryActiveSessions(), dataVer140004ActiveSessions},

		{queryWALFiles(version), dataVer140004WALFiles},
		{queryWALArchiveFiles(version), dataVer140004WALArchiveFiles},

		{queryReplicationStandbyAppDelta(version), dataVer140004ReplStandbyAppDelta},
		{queryReplicationStandbyAppLag(), dataVer140004ReplStandbyAppLag},
		{queryReplicationSlotFiles(version), dataVer140004ReplSlotFiles},

		{queryDatabaseStats(), bumpFixture(t, dataVer140004DatabaseStats, bumps["database_stats"])},
		{queryDatabaseSize(version), dataVer140004DatabaseSize},
		{queryDatabaseConflicts(), dataVer140004DatabaseConflicts},
		{queryDatabaseLocks(), dataVer140004DatabaseLocks},

		{queryConnectableDatabases(), dataVer140004QueryableDatabaseList},
		{queryStatUserTables(false), bumpFixture(t, dataVer140004StatUserTablesDBPostgres, bumps["stat_user_tables"])},
		{queryStatIOUserTables(false), bumpFixture(t, dataVer140004StatIOUserTablesDBPostgres, bumps["statio_user_tables"])},
		{queryStatUserIndexes(false), dataVer140004StatUserIndexesDBPostgres},
	}
}

// bumpFixture adds increments to integer columns of the rows whose first column equals the row key.
func bumpFixture(t *testing.T, data []byte, bumps map[string]map[string]int64) []byte {
	if len(bumps) == 0 {
		return data
	}
	var out bytes.Buffer
	var header []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := sc.Text()
		s := strings.TrimSpace(line)
		if s == "" || strings.HasPrefix(s, "---") {
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		parts := strings.Split(s, "|")
		for i := range parts {
			parts[i] = strings.TrimSpace(parts[i])
		}
		if header == nil {
			header = parts
			out.WriteString(line)
			out.WriteByte('\n')
			continue
		}
		if inc, ok := bumps[parts[0]]; ok {
			for i, col := range header {
				d, ok := inc[col]
				if !ok {
					continue
				}
				if parts[i] == "" {
					parts[i] = strconv.FormatInt(d, 10)
					continue
				}
				v, err := strconv.ParseInt(parts[i], 10, 64)
				require.NoError(t, err, "column %s", col)
				parts[i] = strconv.FormatInt(v+d, 10)
			}
		}
		out.WriteString(strings.Join(parts, " | "))
		out.WriteByte('\n')
	}
	return out.Bytes()
}
