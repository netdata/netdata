// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"cmp"
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Whoever owns the extension, its schema or its objects can put other code behind the names that every reader uses,
// before or after any check. Every reader must refuse an owner who does not have the monitoring role's rights anyway.
func TestQueryStatisticsOwnerPostgreSQL(t *testing.T) {
	for provider, dsnEnv := range map[string]string{
		"pg_stat_statements": testDSNEnv,
		"pg_stat_monitor":    "NETDATA_POSTGRES_PGSM_TEST_DSN",
	} {
		t.Run(provider, func(t *testing.T) { testQueryStatisticsOwner(t, provider, dsnEnv) })
	}
}

func testQueryStatisticsOwner(t *testing.T, provider, dsnEnv string) {
	// Run by an administrator. Extension members are altered one by one: there is no ALTER EXTENSION ... OWNER TO.
	const functionsTo = `DO $$ DECLARE f regprocedure; BEGIN
FOR f IN SELECT d.objid::regprocedure FROM pg_depend d JOIN pg_extension e ON d.refobjid = e.oid
WHERE d.classid = 'pg_proc'::regclass AND d.refclassid = 'pg_extension'::regclass AND d.deptype = 'e' AND e.extname = '{provider}'
LOOP EXECUTE format('ALTER FUNCTION %s OWNER TO {role}', f); END LOOP; END $$`

	always := func(int) bool { return true }
	never := func(int) bool { return false }
	tests := map[string]struct {
		minVersion  int
		public      bool   // the extension is in the public schema instead of one of its own
		attributes  string // of the owner
		creates     bool   // the owner creates the monitoring role
		setup       string // runs before the job starts
		change      string // makes the owner an owner while the job runs
		wantRefused func(version int) bool
		wantObject  string // the object that the refusal names, by default the schema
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
			wantObject:  "schema public",
		},
		"an ordinary role owns the extension": {
			change:      "UPDATE pg_extension SET extowner = '{owner}'::regrole WHERE extname = '{provider}'",
			wantRefused: always,
			wantObject:  "extension {provider}",
		},
		"an ordinary role owns the view": {
			change:      "ALTER VIEW stats.{provider} OWNER TO {owner}",
			wantRefused: always,
			wantObject:  "view stats.{provider}",
		},
		"an ordinary role owns the functions": {
			change:      strings.ReplaceAll(functionsTo, "{role}", "{owner}"),
			wantRefused: always,
			wantObject:  "function stats.",
		},
		"a member of the monitoring role owns the schema": {
			change:      "GRANT {monitor} TO {owner}; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: never,
		},
		"a member that cannot use the monitoring role owns the schema": {
			minVersion:  160000,
			change:      "GRANT {monitor} TO {owner} WITH INHERIT FALSE, SET FALSE; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: always,
		},
		"an administrator of an administrator of the monitoring role owns the schema": {
			minVersion: 160000,
			change: "GRANT {monitor} TO pg_signal_backend WITH ADMIN TRUE; " +
				"GRANT pg_signal_backend TO {owner} WITH ADMIN TRUE, INHERIT FALSE, SET FALSE; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: never,
		},
		"a member that cannot use an administrator of the monitoring role owns the schema": {
			minVersion: 160000,
			change: "GRANT {monitor} TO pg_signal_backend WITH ADMIN TRUE; " +
				"GRANT pg_signal_backend TO {owner} WITH INHERIT FALSE, SET FALSE; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: always,
		},
		"the creator of the monitoring role owns the schema": {
			attributes:  "CREATEROLE",
			creates:     true,
			change:      "ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: never,
		},
		"the creator of a monitoring role that became a superuser owns the schema": {
			attributes:  "CREATEROLE",
			creates:     true,
			change:      "ALTER ROLE {monitor} SUPERUSER; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: always,
		},
		"a member of the role that the monitoring login switches to owns the schema": {
			setup:       "ALTER ROLE {monitor} SET role = 'pg_monitor'",
			change:      "GRANT pg_monitor TO {owner}; ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: always,
		},
		"a role that could grant itself any role before PostgreSQL 16 owns the schema": {
			attributes:  "CREATEROLE",
			change:      "ALTER SCHEMA stats OWNER TO {owner}",
			wantRefused: func(version int) bool { return version >= 160000 },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := openTestCluster(t, dsnEnv)
			if cluster.version < test.minVersion {
				t.Skipf("needs PostgreSQL %d or later", test.minVersion/10000)
			}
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
			schema := "stats"
			if test.public {
				schema = "public"
			}
			placeholders := strings.NewReplacer("{owner}", ownerIdent, "{monitor}", monitorIdent, "{database}", databaseIdent,
				"{schema}", schema, "{provider}", provider, "{role}", "CURRENT_USER")
			asAdmin := func(query string) {
				t.Helper()
				query = placeholders.Replace(query)
				_, err := db.ExecContext(t.Context(), query)
				require.NoError(t, err, query)
			}
			asAdmin("CREATE SCHEMA IF NOT EXISTS {schema}; GRANT USAGE ON SCHEMA {schema} TO PUBLIC")
			asAdmin("CREATE EXTENSION {provider} SCHEMA {schema}")
			asAdmin("GRANT pg_monitor TO {monitor}")
			if test.setup != "" {
				asAdmin(test.setup)
			}

			c := newTestCollector(t, testRoleDSN(t, cluster.dsn, database, monitor, password))
			c.UpdateEvery = 1
			now := time.Now()
			c.now = func() time.Time { return now }
			charted := provider == "pg_stat_statements"
			snapshot := func(advance time.Duration) map[string]float64 {
				t.Helper()
				now = now.Add(advance)
				require.NoError(t, collectCycle(t, c))
				return statementSeriesOf(c)
			}
			functions := func() map[string]*funcapi.FunctionResponse {
				t.Helper()
				responses := map[string]*funcapi.FunctionResponse{"top-queries": callTopQueries(t, c, "totalTime")}
				if cluster.version >= 120000 {
					responses["query-plan"] = queryPlanInfo(t, c)
				}
				return responses
			}
			assertRead := func(series map[string]float64) {
				t.Helper()
				if charted {
					used := series[entriesSeries("used")]
					assert.True(t, used > 0, "the charts must read the extension, used entries: %v", used)
				}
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
			assert.Empty(t, series, "charts from objects that another role can replace")
			wantObject := placeholders.Replace(cmp.Or(test.wantObject, "schema stats"))
			for method, resp := range functions() {
				assert.Equal(t, 503, resp.Status, method)
				assert.Contains(t, resp.Message, "role "+owner+" owns "+wantObject, "%s names the role and the object", method)
			}

			asAdmin("ALTER ROLE {monitor} NOSUPERUSER") // its creator can drop it again
			asAdmin("ALTER DATABASE {database} OWNER TO CURRENT_USER; ALTER SCHEMA {schema} OWNER TO CURRENT_USER")
			asAdmin("ALTER VIEW {schema}.{provider} OWNER TO CURRENT_USER")
			asAdmin(functionsTo)
			asAdmin("UPDATE pg_extension SET extowner = (SELECT oid FROM pg_roles WHERE rolname = current_user) WHERE extname = '{provider}'")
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
