// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// factsQuery returns the server facts query and a reply that reports f.
func factsQuery(f serverFacts) mockQuery {
	b := func(v bool) string {
		if v {
			return "t"
		}
		return "f"
	}
	data := fmt.Appendf(nil, " version | superuser | pg_ls_dir | in_recovery\n---\n %d | %s | %s | %s\n",
		f.version, b(f.superUser), b(f.canExecutePgLsDir), b(f.inRecovery))
	return mockQuery{queryServerFacts(), data}
}

func expectFacts(t *testing.T, m sqlmock.Sqlmock, f serverFacts) {
	t.Helper()
	q := factsQuery(f)
	mockExpect(t, m, q.query, q.rows)
}

var standbyFacts = serverFacts{version: 140004, superUser: true, canExecutePgLsDir: true, inRecovery: true}

// factsCollector returns a collector over sqlmock whose clock advances one update interval per cycle.
func factsCollector(t *testing.T) (*Collector, sqlmock.Sqlmock) {
	t.Helper()
	db, mock := newMock(t)
	c := New()
	c.db = db
	c.MaxDBTables, c.MaxDBIndexes = 0, 0
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	c.dbSelector = matcher.TRUE()
	now := time.Unix(1_000_000, 0)
	c.now = func() time.Time {
		now = now.Add(c.updateInterval())
		return now
	}
	return c, mock
}

// expectFactsCycle expects a superuser's collection cycle on a server that reports f after the collector held prev
// (zero before the first cycle). The first cycle also reads the slow queries and the statement statistics; the first
// cycle and a change of the facts read the settings. fail makes a query of the cycle return its error.
func expectFactsCycle(t *testing.T, m sqlmock.Sqlmock, prev, f serverFacts, fail map[string]error) {
	t.Helper()
	first := prev.version == 0
	qs := []mockQuery{factsQuery(f)}
	if prev != f {
		qs = append(qs,
			mockQuery{querySettingsMaxConnections(), dataVer140004SettingsMaxConnections},
			mockQuery{querySettingsMaxLocksHeld(), dataVer140004SettingsMaxLocksHeld},
		)
	}
	qs = append(qs, superuserCycleQueries(t, f.version, nil)...)
	if first {
		qs = append(qs,
			mockQuery{queryBloat(false), dataVer140004Bloat},
			mockQuery{queryColumnNullStats(false), dataVer140004ColumnsStats},
		)
	}
	expectQueries(t, m, qs, fail, map[string]bool{queryDatabaseConflicts(): !f.inRecovery})
	if first {
		expectStatementsNotInstalled(t, m)
	}
}

// A promotion or a demotion behind the same address shows in the next cycle: recovery conflicts are read and written
// only while the server is a standby, so their charts expire after a promotion and come back after a demotion.
func TestCollector_ServerFactsFollowRoleChange(t *testing.T) {
	c, m := factsCollector(t)
	primary := standbyFacts
	primary.inRecovery = false
	conflicts := []string{
		seriesKey("db_conflicts", "database", "postgres"),
		seriesKey("db_confl_snapshot", "database", "postgres"),
	}

	var prev serverFacts
	for i, facts := range []serverFacts{standbyFacts, primary, standbyFacts} {
		expectFactsCycle(t, m, prev, facts, nil)
		require.NoError(t, collectCycle(t, c), "cycle %d", i)
		prev = facts
		mx := committedSeries(c)
		for _, key := range conflicts {
			if facts.inRecovery {
				assert.Contains(t, mx, key, "cycle %d", i)
			} else {
				assert.NotContains(t, mx, key, "cycle %d", i)
			}
		}
	}
	require.NoError(t, m.ExpectationsWereMet())
}

// An in-place upgrade or a failover to a server of another version switches the version-specific query text and
// reads the connection and lock settings again in the next cycle.
func TestCollector_ServerFactsFollowVersionChange(t *testing.T) {
	c, m := factsCollector(t)
	pg16, pg17 := standbyFacts, standbyFacts
	pg16.version, pg17.version = 160004, 170002

	var prev serverFacts
	for i, facts := range []serverFacts{pg16, pg16, pg17} {
		expectFactsCycle(t, m, prev, facts, nil)
		require.NoError(t, collectCycle(t, c), "cycle %d", i)
		prev = facts
	}
	require.NoError(t, m.ExpectationsWereMet())
}

// A failed read of the facts after the first follows the rules of the other collection queries: a failure of the
// query keeps the facts read before and is tried again, a lost connection fails the cycle.
func TestCollector_ServerFactsReadFailure(t *testing.T) {
	c, m := factsCollector(t)
	primary := standbyFacts
	primary.inRecovery = false
	factsQ := queryServerFacts()

	expectFactsCycle(t, m, serverFacts{}, standbyFacts, nil)
	require.NoError(t, collectCycle(t, c))

	// The read fails on its own (the server was promoted meanwhile): the cycle goes on as a standby's.
	expectFactsCycle(t, m, standbyFacts, standbyFacts, map[string]error{factsQ: pgError("ERROR", "57014")})
	require.NoError(t, collectCycle(t, c))
	assert.Contains(t, committedSeries(c), seriesKey("db_conflicts", "database", "postgres"))

	// Read again in the next cycle, it reports the promotion.
	expectFactsCycle(t, m, standbyFacts, primary, nil)
	require.NoError(t, collectCycle(t, c))
	assert.NotContains(t, committedSeries(c), seriesKey("db_conflicts", "database", "postgres"))

	// A lost connection fails the cycle.
	m.ExpectQuery(factsQ).WillReturnError(pgError("FATAL", "57P01"))
	require.Error(t, collectCycle(t, c))
	require.NoError(t, m.ExpectationsWereMet())
}
