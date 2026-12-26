// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Creates its own database and logins and drops them. Run with MSSQL_DSN of a sysadmin login and
// go test -tags=integration -run TestIntegration_RunningQueries.
func TestIntegration_RunningQueries(t *testing.T) {
	lab := newSessionLab(t)

	t.Run("chain with an idle root", func(t *testing.T) {
		root, middle, leaf := lab.open(t, "root"), lab.open(t, "middle"), lab.open(t, "leaf")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		root.exec("SELECT 1 AS last_statement_of_root")
		middle.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 2")
		// SQL Server would parameterize a simple statement, and so change its text.
		middle.start("UPDATE dbo.t SET v = 2 WHERE id = 1 OPTION (RECOMPILE)")
		lab.waitBlocked(t, middle)
		leaf.start("UPDATE dbo.t SET v = 3 WHERE id = 2 OPTION (RECOMPILE)")
		lab.waitBlocked(t, leaf)

		rows := lab.call(t, "")
		lab.requireSameBlockedSessions(t, rows, middle, leaf)
		assert.Equal(t, map[string]blockingView{
			"root": {
				BlockedSessions: 2,
				Status:          "sleeping",
				Query:           "SELECT 1 AS last_statement_of_root",
			},
			"middle": {
				Parent:          "root",
				BlockedBy:       root.spid(),
				BlockedSessions: 1,
				Status:          "suspended",
				WaitType:        "LCK_M_X",
				WaitCategory:    "Lock",
				Query:           "UPDATE dbo.t SET v = 2 WHERE id = 1 OPTION (RECOMPILE)",
			},
			"leaf": {
				Parent:       "middle",
				BlockedBy:    middle.spid(),
				Status:       "suspended",
				WaitType:     "LCK_M_X",
				WaitCategory: "Lock",
				Query:        "UPDATE dbo.t SET v = 3 WHERE id = 2 OPTION (RECOMPILE)",
			},
		}, rows.blocking("root", "middle", "leaf"))

		for _, app := range []string{"root", "middle", "leaf"} {
			row := rows.byApp[app]
			assert.Equal(t, lab.database, row["Database"], app)
			assert.Equal(t, lab.login, row["Login"], app)
			assert.NotEmpty(t, row["Host"], app)
			assert.NotEmpty(t, row["Client Address"], app)
			for _, column := range []string{"Login Time", "Transaction Start"} {
				require.IsType(t, int64(0), row[column], "%s of %s", column, app)
				at := time.UnixMilli(row[column].(int64))
				assert.WithinDuration(t, lab.now(t), at, time.Minute, "%s of %s", column, app)
			}
			assert.InDelta(t, 5000, row["Duration"], 5000, app)
		}
		assert.Greater(t, rows.byApp["middle"]["Wait Time"], int64(0))
		assert.Contains(t, rows.byApp["middle"]["Wait Resource"], "KEY: ")
		assert.Less(t, rows.position("root"), rows.position("middle"))
		assert.Less(t, rows.position("middle"), rows.position("leaf"))
	})

	t.Run("the waiter starts another request between reads", func(t *testing.T) {
		root, waiter := lab.open(t, "root"), lab.open(t, "waiter")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, waiter)

		rows := lab.callBefore(t, lab.info.sessionQueries().requests, func() {
			root.exec("ROLLBACK")
			lab.eventually(t, "SELECT COUNT(*) FROM sys.dm_exec_sessions WHERE session_id = @id AND status = 'sleeping'", waiter)
			waiter.start("WAITFOR DELAY '00:01:00'")
			lab.waitForDelay(t, waiter)
		})
		require.Contains(t, rows.byApp, "waiter")
		assert.Equal(t, "WAITFOR", rows.byApp["waiter"]["Wait Type"])
		assert.Nil(t, rows.byApp["waiter"]["Blocked By"])
		assert.NotContains(t, rows.byApp, "root")
	})

	t.Run("a blocker starts work after the request read", func(t *testing.T) {
		root, waiter := lab.open(t, "root"), lab.open(t, "waiter")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, waiter)

		rows := lab.callBefore(t, lab.info.sessionQueries().info, func() {
			root.start("SELECT 1 AS earlier_statement; WAITFOR DELAY '00:01:00'")
			lab.waitForDelay(t, root)
		})
		row := rows.byApp["root"]
		require.NotNil(t, row)
		assert.Equal(t, "running", row["Status"])
		assert.Equal(t, 1, row["Blocked Sessions"])
		assert.NotNil(t, row["Request Start"])
		assert.Nil(t, row["Query"])
		assert.Nil(t, row["CPU Time"])
	})

	t.Run("a sleeping session runs another batch before the text lookup", func(t *testing.T) {
		root := lab.open(t, "root")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		rows := lab.callBefore(t, querySessionConnections, func() {
			root.exec("WAITFOR DELAY '00:00:00.050'; SELECT 2 AS later_statement")
		})
		row := rows.byApp["root"]
		require.NotNil(t, row)
		assert.Equal(t, "sleeping", row["Status"])
		assert.NotEmpty(t, row["Client Address"])
		assert.Nil(t, row["Query"])
	})

	t.Run("supplementary character before the active statement", func(t *testing.T) {
		worker := lab.open(t, "unicode")
		worker.start("SELECT N'😀'; WAITFOR DELAY '00:01:00'")
		lab.waitForDelay(t, worker)
		row := lab.call(t, "").byApp["unicode"]
		require.NotNil(t, row)
		assert.Equal(t, "WAITFOR DELAY '00:01:00'", row["Query"])
	})

	t.Run("historical offsets across a clock change", func(t *testing.T) {
		holder, waiter := lab.open(t, "holder"), lab.open(t, "waiter")
		holder.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, waiter)
		// Exercise the pre-2022 fixed-offset SQL even on a newer test server.
		legacy := *lab
		legacy.info = ServerInfo{MajorVersion: 15}
		rows := legacy.call(t, "")
		for _, field := range []string{"Login Time", "Transaction Start", "Request Start"} {
			require.IsType(t, int64(0), rows.byApp["waiter"][field], field)
			assert.WithinDuration(t, lab.now(t), time.UnixMilli(rows.byApp["waiter"][field].(int64)), time.Minute, field)
		}

		for name, tc := range map[string]struct {
			start, now string
			elapsed    time.Duration
		}{
			"spring": {"2026-03-08T01:50:00-05:00", "2026-03-08T03:10:00-04:00", 20 * time.Minute},
			"fall":   {"2026-11-01T01:50:00-04:00", "2026-11-01T02:10:00-05:00", 80 * time.Minute},
		} {
			t.Run(name, func(t *testing.T) {
				if lab.info.MajorVersion < 16 {
					t.Skip("SQL Server does not expose its time zone ID")
				}
				start, err := time.Parse(time.RFC3339, tc.start)
				require.NoError(t, err)
				db := &sessionClockFixture{Queryer: lab.admin, start: tc.start[:19], now: tc.now}
				response := lab.callAs(t, db, "")
				require.Equal(t, 200, response.Status, response.Message)
				rows := newLabRows(t, response)
				assert.Equal(t, start.UnixMilli(), rows.byApp["waiter"]["Request Start"])
				assert.Equal(t, start.UnixMilli(), rows.byApp["holder"]["Login Time"])
				assert.Equal(t, start.UnixMilli(), rows.byApp["holder"]["Transaction Start"])
				assert.Equal(t, tc.elapsed.Milliseconds(), rows.byApp["holder"]["Duration"])
			})
		}
	})

	t.Run("idle session that blocks nobody", func(t *testing.T) {
		inTran, idle := lab.open(t, "in-transaction"), lab.open(t, "only-idle")
		inTran.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		idle.exec("SELECT 1")

		rows := lab.call(t, "")
		assert.Equal(t, map[string]blockingView{
			"in-transaction": {
				Status: "sleeping",
				Query:  "BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1",
			},
		}, rows.blocking("in-transaction", "only-idle"))
		assert.Equal(t, 1, rows.byApp["in-transaction"]["Open Transactions"])

		inTran.exec("COMMIT")
		assert.Empty(t, lab.call(t, "").blocking("in-transaction", "only-idle"))
	})

	t.Run("blocked parallel query", func(t *testing.T) {
		holder, reader := lab.open(t, "holder"), lab.open(t, "parallel")
		holder.exec("BEGIN TRAN; UPDATE dbo.big SET v = 2 WHERE id = 150000")
		reader.start("SELECT pad, SUM(CAST(v AS bigint)) FROM dbo.big GROUP BY pad " +
			"OPTION (MAXDOP 4, USE HINT('ENABLE_PARALLEL_PLAN_PREFERENCE'))")
		lab.waitBlocked(t, reader)
		// The case under test: the request itself names no blocker and waits for its own threads.
		lab.eventually(t, `SELECT COUNT(*) FROM sys.dm_exec_requests
WHERE session_id = @id AND blocking_session_id = 0 AND wait_type LIKE 'CX%'`, reader)

		rows := lab.call(t, "")
		lab.requireSameBlockedSessions(t, rows, reader)
		got := rows.blocking("holder", "parallel")
		assert.True(
			t,
			strings.HasPrefix(got["parallel"].Query, "SELECT pad, SUM(CAST(v AS bigint))"),
			got["parallel"].Query,
		)
		assert.Equal(t, blockingView{
			Parent:       "holder",
			BlockedBy:    holder.spid(),
			Status:       "suspended",
			WaitType:     "LCK_M_S",
			WaitCategory: "Lock",
			Query:        got["parallel"].Query,
		}, got["parallel"])
		assert.Equal(t, 1, got["holder"].BlockedSessions)
	})

	t.Run("chain through a system session", func(t *testing.T) {
		lab.exec(t, `CREATE PROCEDURE dbo.activated AS BEGIN
  DECLARE @h uniqueidentifier;
  BEGIN TRAN;
  RECEIVE TOP (1) @h = conversation_handle FROM dbo.q;
  UPDATE dbo.t SET v = 5 WHERE id = 20;
  UPDATE dbo.t SET v = 5 WHERE id = 10;
  COMMIT;
END`)
		lab.exec(t, `CREATE QUEUE dbo.q WITH STATUS = ON,
  ACTIVATION (STATUS = ON, PROCEDURE_NAME = dbo.activated, MAX_QUEUE_READERS = 1, EXECUTE AS OWNER);
CREATE SERVICE svc ON QUEUE dbo.q ([DEFAULT]);`)
		holder, waiter := lab.open(t, "broker-holder"), lab.open(t, "broker-waiter")
		holder.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 10")
		lab.exec(t, `DECLARE @h uniqueidentifier;
BEGIN DIALOG @h FROM SERVICE svc TO SERVICE 'svc' WITH ENCRYPTION = OFF;
SEND ON CONVERSATION @h ('x');`)
		lab.eventually(t, `SELECT COUNT(*) FROM sys.dm_exec_requests AS r
JOIN sys.dm_exec_sessions AS s ON s.session_id = r.session_id
WHERE s.is_user_process = 0 AND r.blocking_session_id = @id`, holder)
		waiter.start("UPDATE dbo.t SET v = 9 WHERE id = 20")
		lab.waitBlocked(t, waiter)

		rows := lab.call(t, "")
		leaf := rows.byApp["broker-waiter"]
		system := rows.byID[leaf["Parent"]]
		require.NotNil(t, system, "the system session between the two user sessions is missing")
		assert.Nil(t, system["Application"])
		assert.Equal(t, 2, lab.requireSameBlockedSessions(t, rows, waiter))
		assert.Equal(t, "UPDATE dbo.t SET v = 5 WHERE id = 10", system["Query"])
		assert.Equal(t, 1, system["Blocked Sessions"])
		assert.Equal(t, rows.byApp["broker-holder"]["Row ID"], system["Parent"])
		assert.Equal(t, 2, rows.byApp["broker-holder"]["Blocked Sessions"])
	})

	t.Run("idle blocker without a transaction", func(t *testing.T) {
		holder, waiter := lab.open(t, "applock-holder"), lab.open(t, "applock-waiter")
		lock := "EXEC sp_getapplock @Resource = 'nd', @LockMode = 'Exclusive', @LockOwner = 'Session'"
		holder.exec(lock)
		waiter.start(lock)
		lab.waitBlocked(t, waiter)

		got := lab.call(t, "").blocking("applock-holder", "applock-waiter")
		assert.Equal(t, blockingView{
			BlockedSessions: 1,
			Status:          "sleeping",
			Query:           lock,
		}, got["applock-holder"])
		assert.Equal(t, "applock-holder", got["applock-waiter"].Parent)
	})

	t.Run("last text of an idle blocker", func(t *testing.T) {
		lab.exec(t, "CREATE PROCEDURE dbo.take_lock @id int AS UPDATE dbo.t SET v = 7 WHERE id = @id")
		for name, tc := range map[string]struct {
			statement string
			args      []any
			want      string
		}{
			"procedure call": {
				statement: "dbo.take_lock", // the driver sends a bare name as a procedure call
				args:      []any{sql.Named("id", 30)},
				want:      "CREATE PROCEDURE dbo.take_lock @id int AS UPDATE dbo.t SET v = 7 WHERE id = @id",
			},
			"parameterized statement": {
				statement: "UPDATE dbo.t SET v = @v WHERE id = 30",
				args:      []any{sql.Named("v", 8)},
				want:      "UPDATE dbo.t SET v = @v WHERE id = 30",
			},
		} {
			t.Run(name, func(t *testing.T) {
				holder, waiter := lab.open(t, "text-holder"), lab.open(t, "text-waiter")
				holder.exec("BEGIN TRAN")
				holder.exec(tc.statement, tc.args...)
				waiter.start("UPDATE dbo.t SET v = 1 WHERE id = 30")
				lab.waitBlocked(t, waiter)
				assert.Equal(t, blockingView{
					BlockedSessions: 1,
					Status:          "sleeping",
					Query:           tc.want,
				}, lab.call(t, "").blocking("text-holder")["text-holder"])
			})
		}
	})

	t.Run("statement of a module", func(t *testing.T) {
		lab.exec(t, "CREATE PROCEDURE dbo.plain AS BEGIN SELECT 1 AS a; WAITFOR DELAY '00:00:20'; SELECT 2 AS b; END")
		lab.exec(t, "CREATE PROCEDURE dbo.secret WITH ENCRYPTION AS BEGIN WAITFOR DELAY '00:00:20'; END")
		plain, secret := lab.open(t, "plain"), lab.open(t, "secret")
		plain.start("EXEC dbo.plain")
		secret.start("EXEC dbo.secret")
		for _, session := range []*labSession{plain, secret} {
			lab.eventually(
				t,
				"SELECT COUNT(*) FROM sys.dm_exec_requests WHERE session_id = @id AND wait_type = 'WAITFOR'",
				session,
			)
		}
		assert.Equal(t, map[string]blockingView{
			"plain": {
				Status:       "suspended",
				WaitType:     "WAITFOR",
				WaitCategory: "User Wait",
				Query:        "WAITFOR DELAY '00:00:20';",
			},
			"secret": {
				Status:       "suspended",
				WaitType:     "WAITFOR",
				WaitCategory: "User Wait",
				Query:        "-- Text not available: the module is encrypted",
			},
		}, lab.call(t, "").blocking("plain", "secret"))
	})

	t.Run("text of a module that is being changed", func(t *testing.T) {
		lab.exec(t, "CREATE PROCEDURE dbo.changed AS SELECT 1 AS x")
		idle, deploy, caller := lab.open(t, "idle"), lab.open(t, "deploy"), lab.open(t, "caller")
		idle.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		idle.exec("dbo.changed")
		deploy.exec("BEGIN TRAN")
		deploy.exec("ALTER PROCEDURE dbo.changed AS SELECT 2 AS x")
		caller.start("dbo.changed")
		lab.waitBlocked(t, caller)

		started := time.Now()
		rows := lab.call(t, "").blocking("idle", "deploy", "caller")
		assert.Less(t, time.Since(started), 5*time.Second, "the read must not wait for the change to end")
		assert.Equal(t, "-- Text not available: the module is being changed", rows["idle"].Query)
		assert.Equal(t, "ALTER PROCEDURE dbo.changed AS SELECT 2 AS x", rows["deploy"].Query)
		assert.Equal(t, "deploy", rows["caller"].Parent)
	})

	t.Run("sessions that start requests during the read are not idle", func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 2*time.Second)
		defer stop()
		for i := range 30 {
			session := lab.open(t, "short-transactions")
			go func() {
				for ctx.Err() == nil {
					// Not with ctx: a batch that is cancelled leaves its transaction open.
					_, _ = session.conn.ExecContext(session.ctx, fmt.Sprintf(
						"BEGIN TRAN; UPDATE dbo.t SET v = v + 1 WHERE id = %d; WAITFOR DELAY '00:00:00.020'; COMMIT",
						100+i,
					))
					time.Sleep(5 * time.Millisecond)
				}
			}()
		}
		running := 0
		for ctx.Err() == nil {
			for _, row := range lab.call(t, "").byID {
				if row["Application"] != "short-transactions" {
					continue
				}
				running++
				// A blocker can have become idle since the wait for it was read.
				idle := row["Status"] == "sleeping" && row["Blocked Sessions"] == 0
				assert.False(t, idle, "session %v", row["Session"])
			}
		}
		assert.NotZero(t, running)
	})

	t.Run("restricted logins", func(t *testing.T) {
		holder, waiter := lab.open(t, "holder"), lab.open(t, "waiter")
		holder.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 40")
		waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 40")
		lab.waitBlocked(t, waiter)

		permission := lab.info.serverStatePermission()
		granted, refused := lab.newLogin(t), lab.newLogin(t)
		lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", permission, granted.name))

		response := lab.callAs(t, granted.db, "")
		require.Equal(t, 200, response.Status, response.Message)
		want, got := lab.call(t, ""), newLabRows(t, response)
		for _, app := range []string{"holder", "waiter"} {
			for _, rows := range []*labRows{want, got} {
				for _, changing := range []string{"Duration", "Wait Time"} {
					assert.NotNil(t, orNotApplicable(rows.byApp[app], changing), "%s of %s", changing, app)
					delete(rows.byApp[app], changing)
				}
			}
			assert.Equal(t, want.byApp[app], got.byApp[app])
		}

		response = lab.callAs(t, refused.db, "")
		assert.Equal(t, 403, response.Status)
		assert.Equal(t, missingServerPermission(refused.name, permission), response.Message)
	})

	// The longest wait comes first and its blocker, which does not wait, last.
	t.Run("row limit keeps the blockers", func(t *testing.T) {
		var wg sync.WaitGroup
		slots := make(chan struct{}, 30)
		for i := range runningQueriesLimit + 5 {
			session := lab.newSession(t, "crowd")
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				if session.connect() == nil {
					_, _ = session.conn.ExecContext(
						session.ctx,
						fmt.Sprintf("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = %d", 100+i),
					)
				}
			})
		}
		wg.Wait()
		root, middle, leaf := lab.open(t, "root"), lab.open(t, "middle"), lab.open(t, "leaf")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		middle.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 2")
		middle.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, middle)
		leaf.start("UPDATE dbo.t SET v = 3 WHERE id = 2")
		lab.waitBlocked(t, leaf)

		for _, sort := range []string{"", "waitTime", "duration", "cpuTime", "logicalReads"} {
			t.Run("sort "+cmp.Or(sort, "by default"), func(t *testing.T) {
				rows := lab.call(t, sort)
				assert.Len(t, rows.data, runningQueriesLimit)
				for id, row := range rows.byID {
					if parent := row["Parent"]; parent != nil {
						assert.Contains(t, rows.byID, parent, "the parent of row %s", id)
					}
				}
				if sort != "duration" { // the crowd is older than the chain
					got := rows.blocking("root", "middle", "leaf")
					assert.Equal(t, []int{2, 1, 0}, []int{
						got["root"].BlockedSessions,
						got["middle"].BlockedSessions,
						got["leaf"].BlockedSessions,
					})
				}
			})
		}
	})
}

// sessionLab is a database with sessions that a test controls.
type sessionLab struct {
	dsn      *url.URL
	admin    *sql.DB
	database string
	login    string
	info     ServerInfo
}

func newSessionLab(t *testing.T) *sessionLab {
	t.Helper()
	dsn, err := url.Parse(getDSN(t))
	require.NoError(t, err)
	lab := &sessionLab{
		dsn:      dsn,
		database: fmt.Sprintf("nd_sessions_%d", time.Now().UnixNano()),
	}
	lab.admin, err = sql.Open("sqlserver", lab.sessionDSN("nd-lab-admin", "master"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = lab.admin.Close() })

	require.NoError(t, lab.admin.QueryRowContext(t.Context(), `
SELECT SUSER_SNAME(), CAST(PARSENAME(CAST(SERVERPROPERTY('ProductVersion') AS varchar(32)), 4) AS int)`,
	).Scan(&lab.login, &lab.info.MajorVersion))
	lab.exec(t, "USE master; CREATE DATABASE "+lab.database)
	t.Cleanup(func() {
		_, err := lab.admin.ExecContext(context.Background(), fmt.Sprintf(
			"USE master; ALTER DATABASE %[1]s SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE %[1]s",
			lab.database,
		))
		assert.NoError(t, err)
	})
	lab.exec(t, `
CREATE TABLE dbo.t (id int PRIMARY KEY, v int);
INSERT dbo.t SELECT TOP 1000 ROW_NUMBER() OVER (ORDER BY (SELECT 1)), 0 FROM sys.all_objects;
CREATE TABLE dbo.big (id int IDENTITY PRIMARY KEY, v int, pad char(200) DEFAULT 'x');
INSERT dbo.big (v) SELECT TOP 300000 1 FROM sys.all_objects AS a CROSS JOIN sys.all_objects AS b;`)
	return lab
}

func (l *sessionLab) sessionDSN(app, database string) string {
	dsn := *l.dsn
	query := dsn.Query()
	query.Set("app name", app)
	query.Set("database", database)
	dsn.RawQuery = query.Encode()
	return dsn.String()
}

// exec runs a batch in the lab database.
func (l *sessionLab) exec(t *testing.T, batch string) {
	t.Helper()
	if !strings.HasPrefix(batch, "USE ") {
		batch = fmt.Sprintf("EXEC %s.sys.sp_executesql N'%s'", l.database, strings.ReplaceAll(batch, "'", "''"))
	}
	_, err := l.admin.ExecContext(t.Context(), batch)
	require.NoError(t, err)
}

// newEventSession creates an event session, which does not run yet. It is dropped at the end of the test. The definition
// has %[1]s where the name of its file belongs.
func (l *sessionLab) newEventSession(t *testing.T, definition string) string {
	t.Helper()
	name := "nd_it_" + strings.TrimPrefix(l.database, "nd_sessions_")
	l.exec(t, fmt.Sprintf("USE master; CREATE EVENT SESSION [%[1]s] ON SERVER\n"+definition, name))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := l.admin.ExecContext(ctx, fmt.Sprintf("USE master; DROP EVENT SESSION [%s] ON SERVER", name))
		assert.NoError(t, err)
	})
	return name
}

func (l *sessionLab) now(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	require.NoError(t, l.admin.QueryRowContext(t.Context(), "SELECT SYSDATETIMEOFFSET()").Scan(&now))
	return now
}

// eventually waits until a query about a session counts something.
func (l *sessionLab) eventually(t *testing.T, query string, session *labSession) {
	t.Helper()
	require.Eventually(t, func() bool {
		var n int
		err := l.admin.QueryRowContext(t.Context(), query, sql.Named("id", session.id)).Scan(&n)
		return err == nil && n > 0
	}, 15*time.Second, 50*time.Millisecond, "%s never got to the state the test needs", session.app)
}

func (l *sessionLab) waitBlocked(t *testing.T, session *labSession) {
	t.Helper()
	l.eventually(t, `SELECT COUNT(*) FROM sys.dm_os_waiting_tasks
WHERE session_id = @id AND blocking_session_id <> session_id AND wait_type LIKE 'LCK%'`, session)
}

func (l *sessionLab) waitForDelay(t *testing.T, session *labSession) {
	t.Helper()
	l.eventually(t, `SELECT COUNT(*) FROM sys.dm_exec_requests
WHERE session_id = @id AND wait_type = 'WAITFOR'`, session)
}

type labSession struct {
	t    *testing.T
	ctx  context.Context
	app  string
	db   *sql.DB
	conn *sql.Conn
	id   int
}

// newSession prepares a session that ends, with its transaction, when the test does.
func (l *sessionLab) newSession(t *testing.T, app string) *labSession {
	t.Helper()
	db, err := sql.Open("sqlserver", l.sessionDSN(app, l.database))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(func() {
		cancel()
		_ = db.Close()
	})
	return &labSession{
		t:   t,
		ctx: ctx,
		app: app,
		db:  db,
	}
}

func (l *sessionLab) open(t *testing.T, app string) *labSession {
	t.Helper()
	session := l.newSession(t, app)
	require.NoError(t, session.connect())
	return session
}

func (s *labSession) connect() error {
	conn, err := s.db.Conn(s.ctx)
	if err != nil {
		return err
	}
	s.conn = conn
	s.t.Cleanup(func() { _ = conn.Close() })
	return conn.QueryRowContext(s.ctx, "SELECT @@SPID").Scan(&s.id)
}

func (s *labSession) spid() string { return fmt.Sprint(s.id) }

func (s *labSession) exec(statement string, args ...any) {
	s.t.Helper()
	_, err := s.conn.ExecContext(s.ctx, statement, args...)
	require.NoError(s.t, err)
}

// start runs a statement that does not end before the test does.
func (s *labSession) start(statement string) {
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(s.ctx)
	go func() {
		defer close(done)
		_, _ = s.conn.ExecContext(ctx, statement)
	}()
	s.t.Cleanup(func() {
		cancel()
		<-done
	})
}

type labLogin struct {
	name string
	db   *sql.DB
}

func (l *sessionLab) newLogin(t *testing.T) labLogin {
	t.Helper()
	password := "Aa1_" + rand.Text()
	name := "nd_" + strings.ToLower(rand.Text())
	l.exec(t, fmt.Sprintf("USE master; CREATE LOGIN [%s] WITH PASSWORD = '%s'", name, password))
	dsn, err := url.Parse(l.sessionDSN("nd-restricted", "master"))
	require.NoError(t, err)
	dsn.User = url.UserPassword(name, password)
	db, err := sql.Open("sqlserver", dsn.String())
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = l.admin.ExecContext(context.Background(), fmt.Sprintf("DROP LOGIN [%s]", name))
	})
	return labLogin{
		name: name,
		db:   db,
	}
}

func (l *sessionLab) callAs(t *testing.T, db Queryer, sort string) *funcapi.FunctionResponse {
	t.Helper()
	params := funcapi.ResolvedParams{}
	if sort != "" {
		params[paramSort] = funcapi.ResolvedParam{
			IDs: []string{sort},
		}
	}
	return newRouter(&testDeps{
		db:   db,
		info: l.info,
	}, logger.New(), FunctionsConfig{}).Handle(t.Context(), runningQueriesMethodID, params)
}

func (l *sessionLab) call(t *testing.T, sort string) *labRows {
	t.Helper()
	response := l.callAs(t, l.admin, sort)
	require.Equal(t, 200, response.Status, response.Message)
	return newLabRows(t, response)
}

// Keep real queries, sessions and lock state. Supply deterministic local clock
// inputs so the server can exercise both transitions in any season and time zone.
type sessionClockFixture struct {
	Queryer
	start, now string
}

func (f *sessionClockFixture) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	local := "CAST('" + f.start + "' AS datetime)"
	query = strings.NewReplacer(
		"SYSDATETIMEOFFSET()", "CAST('"+f.now+"' AS datetimeoffset)",
		"CURRENT_TIMEZONE_ID()", "N'Eastern Standard Time'",
		"r.start_time", local,
		"s.login_time", local,
		"b.login_time", local,
		", owner.login_time, MIN(", ", "+local+", MIN(",
		"s.last_request_start_time", local,
		"s.last_request_end_time", local,
		"a.transaction_begin_time", local,
	).Replace(query)
	return f.Queryer.QueryContext(ctx, query, args...)
}

// Pause the real reader once at a statement boundary while another connection changes state.
type beforeRead struct {
	Queryer
	statement string
	run       func()
}

func (b *beforeRead) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if query == b.statement && b.run != nil {
		b.run()
		b.run = nil
	}
	return b.Queryer.QueryContext(ctx, query, args...)
}

func (l *sessionLab) callBefore(t *testing.T, statement string, run func()) *labRows {
	t.Helper()
	db := &beforeRead{Queryer: l.admin, statement: statement, run: run}
	response := l.callAs(t, db, "")
	require.Equal(t, 200, response.Status, response.Message)
	require.Nil(t, db.run, "reader did not reach the expected statement")
	return newLabRows(t, response)
}

type labRows struct {
	data  [][]any
	byApp map[string]map[string]any
	byID  map[any]map[string]any
	order map[string]int
}

func newLabRows(t *testing.T, response *funcapi.FunctionResponse) *labRows {
	t.Helper()
	rows := &labRows{
		data:  response.Data.([][]any),
		byApp: make(map[string]map[string]any),
		byID:  make(map[any]map[string]any),
		order: make(map[string]int),
	}
	for i, values := range rows.data {
		row := make(map[string]any)
		for name, column := range response.Columns {
			row[name] = values[column.(map[string]any)["index"].(int)]
		}
		require.NotContains(t, rows.byID, row["Row ID"], "a row key is used twice")
		rows.byID[row["Row ID"]] = row
		if app, ok := row["Application"].(string); ok {
			rows.byApp[app] = row
			rows.order[app] = i
		}
	}
	return rows
}

func (r *labRows) position(app string) int { return r.order[app] }

// blockingView is what a row says about blocking, with sessions named by application.
type blockingView struct {
	Parent          string
	BlockedBy       string
	BlockedSessions int
	Status          string
	WaitType        string
	WaitCategory    string
	Query           string
}

// blocking returns the view of the listed applications that have a row.
func (r *labRows) blocking(apps ...string) map[string]blockingView {
	text := func(v any) string {
		s, _ := v.(string)
		return s
	}
	views := make(map[string]blockingView)
	for _, app := range apps {
		row, ok := r.byApp[app]
		if !ok {
			continue
		}
		view := blockingView{
			BlockedBy:       text(row["Blocked By"]),
			BlockedSessions: row["Blocked Sessions"].(int),
			Status:          text(row["Status"]),
			WaitType:        text(row["Wait Type"]),
			WaitCategory:    text(row["Wait Category"]),
			Query:           text(row["Query"]),
		}
		if parent := row["Parent"]; parent != nil {
			view.Parent = text(r.byID[parent]["Application"])
		}
		views[app] = view
	}
	return views
}

// orNotApplicable returns a value of a row, or a marker where the row has no such value by design.
func orNotApplicable(row map[string]any, column string) any {
	if column == "Wait Time" && row["Wait Type"] == nil {
		return "not waiting"
	}
	return row[column]
}
