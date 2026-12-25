// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"crypto/rand"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The monitoring user may hold SELECT on the info view or only on its columns. Before PostgreSQL 17, that view alone
// tells that a reset removed every entry.
func TestStatementsInfoGrantsPostgreSQL(t *testing.T) {
	for name, test := range map[string]struct {
		privilege string // on pg_stat_statements_info
		readable  bool
	}{
		"the view":        {"SELECT", true},
		"both columns":    {"SELECT (dealloc, stats_reset)", true},
		"only one column": {"SELECT (dealloc)", false},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := openTestCluster(t, testDSNEnv)
			if cluster.version < pgVersion14 {
				t.Skip("pg_stat_statements_info needs PostgreSQL 14 or later")
			}
			suffix, password := strings.ToLower(rand.Text()), rand.Text()
			monitor, database := "netdata_mon_"+suffix, "netdata_info_"+suffix
			monitorIdent := cluster.createLogin(t, monitor, password)
			cluster.createDatabase(t, database)
			adminDB := openTestDB(t, cluster.dsn, database)
			exec := func(query string) {
				t.Helper()
				_, err := adminDB.ExecContext(t.Context(), query)
				require.NoError(t, err, query)
			}
			exec("CREATE EXTENSION pg_stat_statements WITH SCHEMA public")
			exec("GRANT pg_monitor TO " + monitorIdent)
			exec("REVOKE SELECT ON public.pg_stat_statements_info FROM PUBLIC")
			exec("GRANT " + test.privilege + " ON public.pg_stat_statements_info TO " + monitorIdent)

			c := newTestCollector(t, testRoleDSN(t, cluster.dsn, database, monitor, password))
			c.UpdateEvery = 1
			now := time.Now()
			c.now = func() time.Time { return now }
			snapshotAfterReset := func(calls int) {
				t.Helper()
				exec("SELECT pg_stat_statements_reset()")
				for range calls {
					exec("SELECT pg_sleep(0.005)")
				}
				now = now.Add(10 * time.Second)
				require.NoError(t, collectCycle(t, c))
			}

			snapshotAfterReset(2)
			before := c.stmts.facts.now
			snapshotAfterReset(5)

			series := statementSeriesOf(c)
			_, evictions := series[evictionsSeries]
			assert.Equal(t, test.readable, evictions, "evictions")
			if !test.readable {
				assert.True(t, series[entriesSeries("used")] > 0, "the other statement charts do not need the view")
				return
			}
			var queryID int64
			require.NoError(t, adminDB.QueryRowContext(t.Context(), `SELECT queryid FROM public.pg_stat_statements
WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND query LIKE 'SELECT pg_sleep(%'`).Scan(&queryID))
			calls := math.NaN()
			for key, rate := range series {
				if strings.HasPrefix(key, "statement_calls") && strings.Contains(key, fmt.Sprintf("%d", queryID)) {
					calls = rate * (c.stmts.facts.now - before)
				}
			}
			assert.InDelta(t, 5, calls, 1e-6, "calls since the reset")
		})
	}
}
