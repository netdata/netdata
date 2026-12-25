// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The owner of the extension's schema or of the extension can replace the statistics view between any check and the
// read that follows it. Every reader must refuse an owner who does not have the monitoring role's rights anyway.
func TestQueryStatisticsOwnerPostgreSQL(t *testing.T) {
	always := func(int) bool { return true }
	never := func(int) bool { return false }
	tests := map[string]struct {
		public      bool   // the extension is in the public schema instead of one of its own
		attributes  string // of the owner
		creates     bool   // the owner creates the monitoring role
		change      string // makes the owner an owner while the job runs
		wantRefused func(version int) bool
	}{
		"a superuser owns the schema": {
			attributes:  "SUPERUSER",
			change:      "ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: never,
		},
		"an ordinary role owns the schema": {
			change:      "ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: always,
		},
		"an ordinary role owns the database": {
			public:      true,
			change:      "ALTER DATABASE {database} OWNER TO {owner}",
			wantRefused: func(version int) bool { return version >= pgVersion15 },
		},
		"an ordinary role owns the extension": {
			change:      "UPDATE pg_extension SET extowner = '{owner}'::regrole WHERE extname = 'pg_stat_statements'",
			wantRefused: always,
		},
		"a member of the monitoring role owns the schema": {
			change:      "GRANT {monitor} TO {owner}; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: never,
		},
		"the creator of the monitoring role owns the schema": {
			attributes:  "CREATEROLE",
			creates:     true,
			change:      "ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: never,
		},
		"a role that could grant itself any role before PostgreSQL 16 owns the schema": {
			attributes:  "CREATEROLE",
			change:      "ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: func(version int) bool { return version >= 160000 },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := openQueryPlanTestCluster(t, testDSNEnv)
			suffix, password := strings.ToLower(rand.Text()), rand.Text()
			monitor, owner, database := "netdata_mon_"+suffix, "netdata_owner_"+suffix, "netdata_owned_"+suffix
			ownerIdent := cluster.createLogin(t, owner, password)
			_, err := cluster.admin.ExecContext(t.Context(), "ALTER ROLE "+ownerIdent+" "+test.attributes+" LOGIN")
			require.NoError(t, err)
			creator := cluster
			if test.creates {
				creator.admin = openTestDB(t, testRoleDSN(t, cluster.dsn, cluster.database, owner, password), "")
			}
			monitorIdent := creator.createLogin(t, monitor, password)
			databaseIdent := cluster.createDatabase(t, database)
			db := openTestDB(t, cluster.dsn, database)
			asAdmin := func(query string) {
				t.Helper()
				query = strings.NewReplacer("{owner}", ownerIdent, "{monitor}", monitorIdent, "{database}", databaseIdent).Replace(query)
				_, err := db.ExecContext(t.Context(), query)
				require.NoError(t, err, query)
			}
			schema := "stats"
			if test.public {
				schema = "public"
			} else {
				asAdmin("CREATE SCHEMA stats; GRANT USAGE ON SCHEMA stats TO PUBLIC")
			}
			asAdmin("CREATE EXTENSION pg_stat_statements SCHEMA " + schema)
			asAdmin("GRANT pg_monitor TO {monitor}")

			c := newTestCollector(t, testRoleDSN(t, cluster.dsn, database, monitor, password))
			c.UpdateEvery = 1
			now := time.Now()
			c.now = func() time.Time { return now }
			snapshot := func(advance time.Duration) map[string]float64 {
				t.Helper()
				now = now.Add(advance)
				require.NoError(t, collectCycle(t, c))
				return statementSeriesOf(c)
			}
			functions := func() map[string]*funcapi.FunctionResponse {
				t.Helper()
				return map[string]*funcapi.FunctionResponse{
					"top-queries": callTopQueries(t, c, "totalTime"),
					"query-plan":  queryPlanInfo(t, c),
				}
			}
			assertRead := func(series map[string]float64) {
				t.Helper()
				used := series[entriesSeries("used")]
				assert.True(t, used > 0, "the charts must read the extension, used entries: %v", used)
				for method, resp := range functions() {
					assert.Equal(t, 200, resp.Status, "%s: %s", method, resp.Message)
				}
			}

			assertRead(snapshot(0))

			asAdmin(test.change)
			series := snapshot(10 * time.Second)
			if !test.wantRefused(cluster.version) {
				assertRead(series)
				return
			}
			assert.Empty(t, series, "charts from a view that another role can replace")
			for method, resp := range functions() {
				assert.Equal(t, 503, resp.Status, method)
				assert.Contains(t, resp.Message, owner, "%s names the role", method)
			}

			asAdmin("ALTER DATABASE {database} OWNER TO CURRENT_USER; ALTER SCHEMA " + pgx.Identifier{schema}.Sanitize() + " OWNER TO CURRENT_USER")
			asAdmin("UPDATE pg_extension SET extowner = (SELECT oid FROM pg_roles WHERE rolname = current_user) WHERE extname = 'pg_stat_statements'")
			assertRead(snapshot(statementDetectEvery))
		})
	}
}

// queryPlanInfo requests Query Plan's statement choices, which come from the statistics view.
func queryPlanInfo(t *testing.T, c *Collector) *funcapi.FunctionResponse {
	t.Helper()
	router, ok := c.funcRouter.(funcapi.RawMethodHandler)
	require.True(t, ok)
	ctx, cancel := funcapi.WithMethodTimeout(context.Background(), c.funcRouter, "query-plan")
	defer cancel()
	return router.HandleRaw(ctx, funcapi.RawMethodRequest{Method: "query-plan", Info: true})
}
