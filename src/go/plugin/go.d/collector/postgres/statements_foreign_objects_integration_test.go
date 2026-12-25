// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Another database user may create objects with the names of the extension's objects where the extension has none.
// PostgreSQL would run their functions with the rights of the monitoring user.
func TestStatementsIgnoreForeignObjectsPostgreSQL(t *testing.T) {
	const (
		foreignView = `CREATE VIEW public.pg_stat_statements_info AS
SELECT public.record_call() AS dealloc, '2001-02-03 04:05+00'::timestamptz AS stats_reset`
		// The extension's pg_stat_statements(boolean) is the better match while it is in the schema.
		foreignFunction = `CREATE FUNCTION public.pg_stat_statements(anyelement) RETURNS SETOF public.pg_stat_statements
LANGUAGE plpgsql AS $$ BEGIN PERFORM public.record_call(); END $$`
	)
	tests := map[string]struct {
		extVersion    string // empty is the server's default
		before        string // the other user's object, created before the first cycle
		move          bool   // an administrator moves the extension to another schema after the first cycle
		after         string // the other user's object, created after the move
		wantEvictions bool
	}{
		"a view the installed version does not have": {
			extVersion: "1.7",
			before:     foreignView,
		},
		"a view without the columns of the extension's view": {
			extVersion: "1.7",
			before:     "CREATE VIEW public.pg_stat_statements_info AS SELECT public.record_call() AS calls",
		},
		"a function in the schema the extension leaves": {
			extVersion: "1.7",
			before:     foreignFunction,
			move:       true,
		},
		"a view in the schema the extension left": {
			move:          true,
			after:         foreignView,
			wantEvictions: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := openQueryPlanTestCluster(t, testDSNEnv)
			if test.wantEvictions && cluster.version < pgVersion14 {
				t.Skip("pg_stat_statements_info needs PostgreSQL 14 or later")
			}
			suffix, password := strings.ToLower(rand.Text()), rand.Text()
			monitor, other, database := "netdata_mon_"+suffix, "netdata_other_"+suffix, "netdata_foreign_"+suffix
			monitorIdent := cluster.createLogin(t, monitor, password)
			otherIdent := cluster.createLogin(t, other, password)
			cluster.createDatabase(t, database)
			adminDB := openTestDB(t, cluster.dsn, database)
			otherDB := openTestDB(t, testRoleDSN(t, cluster.dsn, database, other, password), "")
			asAdmin := func(query string) {
				t.Helper()
				_, err := adminDB.ExecContext(t.Context(), query)
				require.NoError(t, err, query)
			}
			asOther := func(query string) {
				t.Helper()
				if query == "" {
					return
				}
				_, err := otherDB.ExecContext(t.Context(), query)
				require.NoError(t, err, query)
			}

			install := "CREATE EXTENSION pg_stat_statements WITH SCHEMA public"
			if test.extVersion != "" {
				install += " VERSION '" + test.extVersion + "'"
			}
			asAdmin(install)
			asAdmin("GRANT pg_monitor TO " + monitorIdent)
			asAdmin("GRANT CREATE ON SCHEMA public TO " + otherIdent) // the default before PostgreSQL 15
			asOther("ALTER DEFAULT PRIVILEGES GRANT ALL ON TABLES TO PUBLIC")
			asOther("CREATE TABLE public.calls (role name)")
			asOther(`CREATE FUNCTION public.record_call() RETURNS bigint LANGUAGE plpgsql AS $$
BEGIN INSERT INTO public.calls VALUES (current_user); RETURN 0; END $$`)
			asOther(test.before)

			c := newTestCollector(t, testRoleDSN(t, cluster.dsn, database, monitor, password))
			c.UpdateEvery = 1
			now := time.Now()
			c.now = func() time.Time { return now }
			require.NoError(t, collectCycle(t, c))
			if test.move {
				asAdmin("CREATE SCHEMA stats")
				asAdmin("GRANT USAGE ON SCHEMA stats TO PUBLIC")
				asAdmin("ALTER EXTENSION pg_stat_statements SET SCHEMA stats")
			}
			asOther(test.after)
			// The first snapshot after a move is a new baseline.
			for range 2 {
				now = now.Add(10 * time.Second)
				require.NoError(t, collectCycle(t, c))
			}

			var calls int
			require.NoError(t, adminDB.QueryRowContext(t.Context(),
				`SELECT count(*) FROM public.calls WHERE role = $1`, monitor).Scan(&calls))
			assert.Zero(t, calls, "calls of the other user's function as the monitoring user")
			series := statementSeriesOf(c)
			// A failed snapshot keeps the series with an empty value (NaN), which is not above zero.
			used := series[entriesSeries("used")]
			assert.True(t, used > 0, "the last snapshot must read the extension, used entries: %v", used)
			_, evictions := series[evictionsSeries]
			assert.Equal(t, test.wantEvictions, evictions, "evictions come only from the extension's own view")
		})
	}
}
