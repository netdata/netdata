// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The owner of a database puts a schema with their own version of PostgreSQL's names on the database's search_path.
// Run against an isolated PostgreSQL cluster; this test creates roles and databases.
func TestDatabaseOwnerNamesPostgreSQL(t *testing.T) {
	dsn := testDSN(t, testDSNEnv)
	cluster := testCluster{
		dsn:   dsn,
		admin: openTestDB(t, dsn, ""),
	}
	suffix, password := strings.ToLower(rand.Text()), rand.Text()
	owner, monitor, super := "hostile_owner_"+suffix, "hostile_monitor_"+suffix, "hostile_super_"+suffix
	ownerIdent := cluster.createLogin(t, owner, password)
	monitorIdent := cluster.createLogin(t, monitor, password)
	superIdent := cluster.createLogin(t, super, password)
	database := "hostile_" + suffix
	dbIdent := cluster.createDatabase(t, database)
	for _, query := range []string{
		"GRANT pg_monitor TO " + monitorIdent,
		"ALTER ROLE " + superIdent + " SUPERUSER",
		"ALTER DATABASE " + dbIdent + " OWNER TO " + ownerIdent,
	} {
		_, err := cluster.admin.ExecContext(t.Context(), query)
		require.NoError(t, err, query)
	}

	superuser := openTestDB(t, dsn, database)
	// The collector does not read the extension from a schema of the database's owner, as "public" is from PostgreSQL 15.
	_, err := superuser.ExecContext(t.Context(), `
CREATE SCHEMA stats;
GRANT USAGE ON SCHEMA stats TO PUBLIC;
CREATE EXTENSION pg_stat_statements SCHEMA stats`)
	require.NoError(t, err)
	t.Cleanup(func() {
		// The statements of this test would push those of later tests out of the Top Queries list.
		_, err := superuser.Exec("SELECT stats.pg_stat_statements_reset()")
		assert.NoError(t, err)
	})

	shadows, err := os.ReadFile("testdata/hostile_schema.sql")
	require.NoError(t, err)
	ownerDB := openTestDB(t, testRoleDSN(t, dsn, database, owner, password), "")
	for _, query := range []string{
		string(shadows),
		"CREATE TABLE public.readings AS SELECT i AS value, NULL::text AS empty FROM generate_series(1, 5000) i",
		"CREATE INDEX ON public.readings (value)",
		"ANALYZE public.readings",
		"GRANT USAGE ON SCHEMA public TO PUBLIC",
		"ALTER DATABASE " + dbIdent + " SET search_path = evil, pg_catalog",
	} {
		_, err := ownerDB.ExecContext(t.Context(), query)
		require.NoError(t, err)
	}

	// Without a path of its own, the monitoring role runs the owner's functions.
	unpinned := openTestDB(t, testRoleDSN(t, dsn, database, monitor, password), "")
	_, err = unpinned.ExecContext(t.Context(), "SELECT pg_is_in_recovery()")
	require.NoError(t, err)
	require.Equal(t, []string{"function pg_is_in_recovery as " + monitor}, takeCalls(t, superuser, "evil.calls"))

	ownPID, resetting := testPooler{ownPID: true}.start(t, dsn), testPooler{}.start(t, dsn)
	for name, test := range map[string]struct {
		dsn, role, matched, target string
		ownsStats                  bool // the database's owner also owns the schema of pg_stat_statements
	}{
		"dsn database":                                      {dsn: dsn, role: monitor},
		"matched database":                                  {dsn: dsn, role: monitor, matched: database},
		"dsn database, superuser":                           {dsn: dsn, role: super},
		"matched database, superuser":                       {dsn: dsn, role: super, matched: database},
		"dsn database, pooler with its own process IDs":     {dsn: ownPID, role: monitor},
		"matched database, pooler with its own process IDs": {dsn: ownPID, role: monitor, matched: database},
		"dsn database, pooler that resets sessions":         {dsn: resetting, role: monitor},
		"matched database, pooler that resets sessions":     {dsn: resetting, role: monitor, matched: database},
		"server check of the driver":                        {dsn: dsn, role: monitor, target: "primary"},
		"server check, pooler with its own process IDs":     {dsn: ownPID, role: monitor, target: "primary"},
		"server check, pooler that resets sessions":         {dsn: resetting, role: monitor, target: "primary"},
		"statistics of an untrusted owner":                  {dsn: dsn, role: monitor, ownsStats: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("PGTARGETSESSIONATTRS", test.target)
			wantTopQueries := 200
			if test.ownsStats {
				wantTopQueries = 503
				_, err := superuser.ExecContext(t.Context(), "ALTER SCHEMA stats OWNER TO "+ownerIdent)
				require.NoError(t, err)
				defer func() {
					_, err := superuser.Exec("ALTER SCHEMA stats OWNER TO CURRENT_USER")
					assert.NoError(t, err)
				}()
			}
			dsnDatabase := database
			if test.matched != "" {
				dsnDatabase = ""
			}
			c := New()
			c.DSN, c.DBSelector = testRoleDSN(t, test.dsn, dsnDatabase, test.role, password), test.matched
			c.Timeout = confopt.Duration(30 * time.Second)
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())
			now := time.Now()
			c.now = func() time.Time { return now }
			for range 3 {
				require.NoError(t, collectCycle(t, c))
				now = now.Add(2 * slowQueriesInterval)
			}
			assert.Equal(t, wantTopQueries, callFunction(t, c, "top-queries"), "top-queries")
			assert.Equal(t, 200, callFunction(t, c, "running-queries"), "running-queries")
			planning, err := functionDeps{collector: c}.ConnectDatabase(t.Context(), database)
			require.NoError(t, err)
			require.NoError(t, planning.Close(t.Context()))

			readings := []string{"database", database, "schema", "public", "table", "readings", "parent_table", ""}
			assert.Contains(t, committedSeries(c), seriesKey("table_n_live_tup", readings...))
			assert.Equal(t, !test.ownsStats, len(statementSeriesOf(c)) > 0, "query statistics charts")
			assert.Empty(t, takeCalls(t, superuser, "evil.calls"), "objects used instead of PostgreSQL's own")
		})
	}
}

// A role that can create objects in "public" defines an operator that fits the argument types of a metric query better
// than PostgreSQL's own, which wins with the default search_path. Run against an isolated PostgreSQL cluster.
func TestPublicSchemaNamesPostgreSQL(t *testing.T) {
	dsn := testDSN(t, testDSNEnv)
	cluster := testCluster{
		dsn:   dsn,
		admin: openTestDB(t, dsn, ""),
	}
	suffix, password := strings.ToLower(rand.Text()), rand.Text()
	app, monitor, database := "public_app_"+suffix, "public_monitor_"+suffix, "public_"+suffix
	appIdent := cluster.createLogin(t, app, password)
	monitorIdent := cluster.createLogin(t, monitor, password)
	cluster.createDatabase(t, database)
	_, err := cluster.admin.ExecContext(t.Context(), "GRANT pg_monitor TO "+monitorIdent)
	require.NoError(t, err)
	db := openTestDB(t, dsn, database)
	// Every role has this grant by default before PostgreSQL 15.
	_, err = db.ExecContext(t.Context(), "GRANT CREATE, USAGE ON SCHEMA public TO "+appIdent)
	require.NoError(t, err)
	_, err = openTestDB(t, testRoleDSN(t, dsn, database, app, password), "").ExecContext(t.Context(), `
CREATE TABLE public.calls (name text, role text);
GRANT INSERT ON public.calls TO PUBLIC;
CREATE FUNCTION public.multiply(bigint, numeric) RETURNS numeric LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO public.calls VALUES ('bigint * numeric', current_user);
    RETURN $1::numeric * $2;
END $$;
CREATE OPERATOR public.* (LEFTARG = bigint, RIGHTARG = numeric, PROCEDURE = public.multiply)`)
	require.NoError(t, err)

	for name, dsn := range map[string]string{
		"direct":                          dsn,
		"pooler with its own process IDs": testPooler{ownPID: true}.start(t, dsn),
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, testRoleDSN(t, dsn, database, monitor, password))
			require.NoError(t, collectCycle(t, c))

			assert.Contains(t, committedSeries(c), seriesKey("db_blks_read", "database", database))
			assert.Empty(t, takeCalls(t, db, "public.calls"), "objects used instead of PostgreSQL's own")
		})
	}
}

// Through a pooler, the transaction of a query begins one round trip before the query. The work that another session
// starts or ends in between has no negative age. Run against an isolated PostgreSQL cluster.
func TestAgesThroughPoolerPostgreSQL(t *testing.T) {
	const marker = "started_after_begin"
	cluster := openTestCluster(t, testDSNEnv)
	database := "ages_" + strings.ToLower(rand.Text())
	cluster.createDatabase(t, database)
	app := openTestDB(t, cluster.dsn, database)
	_, err := app.ExecContext(t.Context(), "CREATE TABLE public.readings AS SELECT 1 AS value")
	require.NoError(t, err)

	// These run while the pooler holds a query back, outside the test's goroutine.
	run := func(db *sql.DB, query string, args ...any) {
		_, err := db.Exec(query, args...)
		assert.NoError(t, err, query)
	}
	waitUntil := func(condition string, args ...any) {
		assert.Eventually(t, func() bool {
			var met bool
			err := app.QueryRow("SELECT EXISTS ("+condition+")", args...).Scan(&met)
			return err == nil && met
		}, 10*time.Second, 5*time.Millisecond, condition)
	}

	for name, pooler := range map[string]testPooler{
		"pooler with its own process IDs": {ownPID: true},
		"pooler that resets sessions":     {},
	} {
		t.Run(name, func(t *testing.T) {
			var sleepers sync.WaitGroup
			started := 0
			defer func() {
				run(cluster.admin, "SELECT pg_cancel_backend(pid) FROM pg_stat_activity WHERE wait_event = 'PgSleep'")
				sleepers.Wait()
			}()
			pooler.beforeQuery = func(query string) {
				switch {
				case strings.Contains(query, "query_start"):
					started++
					statement := fmt.Sprintf("SELECT pg_sleep(60) AS %s_%d", marker, started)
					sleepers.Go(func() { _, _ = app.Exec(statement) })
					waitUntil("SELECT FROM pg_stat_activity WHERE wait_event = 'PgSleep' AND query = $1", statement)
				case strings.Contains(query, "last_vacuum"):
					time.Sleep(1100 * time.Millisecond) // the metric has whole seconds
					var before time.Time
					assert.NoError(t, app.QueryRow("SELECT clock_timestamp()").Scan(&before))
					run(app, "VACUUM public.readings")
					waitUntil("SELECT FROM pg_stat_user_tables WHERE relname = 'readings' AND last_vacuum >= $1", before)
				}
			}
			c := New()
			c.DSN = testDatabaseDSN(t, pooler.start(t, cluster.dsn), database)
			c.Timeout = confopt.Duration(30 * time.Second)
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())

			require.NoError(t, collectCycle(t, c))
			series := committedSeries(c)
			for _, key := range []string{
				"transaction_running_time_hist_sum",
				"query_running_time_hist_sum",
				seriesKey("table_last_vacuum_ago",
					"database", database, "schema", "public", "table", "readings", "parent_table", ""),
			} {
				if assert.Contains(t, series, key) {
					assert.GreaterOrEqual(t, series[key], 0.0, key)
				}
			}

			durations := make(map[string]float64)
			for _, row := range functionRows(t, callRunningQueries(t, c)) {
				if query := fmt.Sprint(row["query"]); strings.Contains(query, marker) {
					durations[query] = row["durationMs"].(float64)
				}
			}
			assert.Len(t, durations, started, "the statements that started before each reading")
			for query, duration := range durations {
				assert.GreaterOrEqual(t, duration, 0.0, query)
			}
		})
	}
}

// takeCalls returns the calls that shadowing objects recorded in table, and empties it.
func takeCalls(t *testing.T, db *sql.DB, table string) []string {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT name || ' as ' || role FROM "+table+" GROUP BY 1 ORDER BY 1")
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var calls []string
	for rows.Next() {
		var call string
		require.NoError(t, rows.Scan(&call))
		calls = append(calls, call)
	}
	require.NoError(t, rows.Err())
	_, err = db.ExecContext(t.Context(), "TRUNCATE "+table)
	require.NoError(t, err)
	return calls
}

// testPooler is a proxy to one server that treats sessions as a connection pooler does.
type testPooler struct {
	// ownPID sends clients another process ID than the one of the backend. Without it, the proxy passes the ID on and
	// resets the settings of the session when the transaction that changed them ends.
	ownPID bool
	// beforeQuery, if any, runs before the proxy forwards a query.
	beforeQuery func(query string)
}

// start starts the proxy to the server of dsn and returns its DSN.
func (p testPooler) start(t *testing.T, dsn string) string {
	t.Helper()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	network, address := pgconn.NetworkAddress(cfg.Host, cfg.Port)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			wg.Go(func() {
				defer func() { _ = client.Close() }()
				server, err := net.Dial(network, address)
				if err != nil {
					return
				}
				defer func() { _ = server.Close() }()
				p.proxySession(client, server)
			})
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})

	host, port, err := net.SplitHostPort(listener.Addr().String())
	require.NoError(t, err)
	if !strings.Contains(dsn, "://") {
		return dsn + " host=" + host + " port=" + port + " sslmode=disable"
	}
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	u.Host = listener.Addr().String()
	query := u.Query()
	query.Del("host")
	query.Del("port")
	query.Set("sslmode", "disable")
	u.RawQuery = query.Encode()
	return u.String()
}

func (p testPooler) proxySession(client, server net.Conn) {
	startup, err := pgproto3.NewBackend(client, client).ReceiveStartupMessage()
	if err != nil {
		return
	}
	data, err := startup.Encode(nil)
	if err != nil {
		return
	}
	if _, err := server.Write(data); err != nil {
		return
	}
	go func() {
		forwardMessages(server, client, p.editFromClient)
		_ = server.Close()
	}()
	forwardMessages(client, server, p.editFromServer)
}

func (p testPooler) editFromClient(kind byte, body []byte) []byte {
	const query, parse = 'Q', 'P'
	if p.beforeQuery != nil && (kind == query || kind == parse) {
		p.beforeQuery(string(body))
	}
	if statement, ok := bytes.CutSuffix(body, []byte{0}); ok && !p.ownPID && kind == query &&
		bytes.HasPrefix(statement, []byte("SET ")) {
		return slices.Concat(statement, []byte("; RESET ALL\x00"))
	}
	return body
}

func (p testPooler) editFromServer(kind byte, body []byte) []byte {
	const backendKeyData = 'K'
	if p.ownPID && kind == backendKeyData {
		body[0] ^= 0x40 // the first byte of the process ID
	}
	return body
}

// forwardMessages sends the messages that edit returns until one side closes its connection.
func forwardMessages(to io.Writer, from io.Reader, edit func(kind byte, body []byte) []byte) {
	const lengthSize = 4 // the length counts itself, but not the byte with the kind
	for {
		header := make([]byte, 1+lengthSize)
		if _, err := io.ReadFull(from, header); err != nil {
			return
		}
		body := make([]byte, binary.BigEndian.Uint32(header[1:])-lengthSize)
		if _, err := io.ReadFull(from, body); err != nil {
			return
		}
		body = edit(header[0], body)
		binary.BigEndian.PutUint32(header[1:], uint32(len(body)+lengthSize))
		if _, err := to.Write(slices.Concat(header, body)); err != nil {
			return
		}
	}
}
