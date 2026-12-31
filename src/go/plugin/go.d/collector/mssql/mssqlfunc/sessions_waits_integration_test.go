// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Needs a server on which nothing else runs. Creates its own database and drops it. Run with MSSQL_DSN of a sysadmin
// login and go test -tags=integration -run TestIntegration_MemoryShortage.
func TestIntegration_MemoryShortage(t *testing.T) {
	lab := newSessionLab(t)
	// Queries that get their memory and then wait for a lock keep it without using a CPU.
	locker := lab.open(t, "locker")
	locker.exec("BEGIN TRAN; UPDATE dbo.big SET v = 2 WHERE id = 150000")
	sorting := func(app string, percent int) *labSession {
		session := lab.open(t, app)
		session.start(fmt.Sprintf(
			"SELECT pad, v FROM dbo.big ORDER BY v, pad, id OPTION (MAXDOP 1, MIN_GRANT_PERCENT = %d)", percent,
		))
		lab.eventually(t, "SELECT COUNT(*) FROM sys.dm_exec_query_memory_grants WHERE session_id = @id", session)
		return session
	}
	waitsForMemory := func(session *labSession) bool {
		var n int
		require.NoError(t, lab.admin.QueryRowContext(
			t.Context(),
			"SELECT COUNT(*) FROM sys.dm_exec_query_memory_grants WHERE session_id = @id AND grant_time IS NULL",
			sql.Named("id", session.id),
		).Scan(&n))
		return n > 0
	}

	// The largest holder is not the one with the lowest number.
	sorting("small", 10)
	largest := sorting("largest", 100)
	require.False(t, waitsForMemory(largest))
	var waiters []*labSession
	for i := range 30 {
		session := sorting(fmt.Sprintf("query %d", i), 70)
		if waitsForMemory(session) {
			waiters = append(waiters, session)
		}
		if len(waiters) == 2 {
			break
		}
	}
	require.Len(t, waiters, 2, "the server has too much memory for this test")
	// Its workers wait for the lock as well.
	parallel := lab.open(t, "parallel")
	parallel.start(`SELECT SUM(CAST(v AS bigint)) FROM dbo.big
OPTION (MAXDOP 4, USE HINT('ENABLE_PARALLEL_PLAN_PREFERENCE'))`)
	lab.waitBlocked(t, parallel)

	t.Run("the largest holder is the blocker", func(t *testing.T) {
		rows := lab.call(t, "").blocking("largest", waiters[0].app, waiters[1].app)
		for _, waiter := range waiters {
			assert.Equal(t, "largest", rows[waiter.app].Parent)
			assert.Equal(t, "RESOURCE_SEMAPHORE", rows[waiter.app].WaitType)
			assert.Regexp(t, "^"+largest.spid()+", ", rows[waiter.app].BlockedBy)
			lab.eventually(t, fmt.Sprintf(`SELECT COUNT(*) FROM sys.dm_os_waiting_tasks
WHERE session_id = @id AND blocking_session_id = %d AND wait_type = 'RESOURCE_SEMAPHORE'`, largest.id), waiter)
		}
		// It waits for a lock itself, and SQL Server names the locker or another session in the same queue.
		assert.NotEmpty(t, rows["largest"].Parent)
		assert.GreaterOrEqual(t, rows["largest"].BlockedSessions, 2)
	})

	t.Run("no read needs memory", func(t *testing.T) {
		db := &recordingQueryer{
			Queryer:    lab.admin,
			statements: make(map[string][]any),
		}
		server, err := readSampledServer(t.Context(), db)
		require.NoError(t, err)
		reader := sessionReader{
			db:     db,
			server: server.info,
		}
		rows, err := reader.readSessions(t.Context(), true)
		require.NoError(t, err)
		require.NoError(t, reader.readDetails(t.Context(), rows))
		rows[0].session.application = "SQLAgent - TSQL JobStep (Job 0xE135438585932E4D874044E0DC12268B : Step 1)"
		reader.nameAgentJobs(t.Context(), make(agentJobNames), rows)
		for _, view := range []string{
			"dm_os_sys_info", "dm_os_waiting_tasks", "dm_exec_query_memory_grants", "dm_tran_active_transactions",
			"dm_exec_connections", "sys.databases", "dm_exec_sql_text", "sysjobs",
		} {
			require.Condition(t, func() bool {
				return slices.ContainsFunc(
					slices.Collect(maps.Keys(db.statements)),
					regexp.MustCompile(view).MatchString,
				)
			}, "%s was not read", view)
		}

		conn, err := lab.admin.Conn(t.Context())
		require.NoError(t, err)
		defer conn.Close()
		_, err = conn.ExecContext(t.Context(), "SET SHOWPLAN_XML ON")
		require.NoError(t, err)
		grants := func(statement string) []string {
			var plan string
			require.NoError(t, conn.QueryRowContext(t.Context(), statement).Scan(&plan), statement)
			require.Contains(t, plan, "ShowPlanXML")
			return regexp.MustCompile(`SerialRequiredMemory="[1-9][0-9]*"`).FindAllString(plan, -1)
		}
		for statement, args := range db.statements {
			// A statement with parameters has no plan of its own here.
			declared := ""
			for _, arg := range args {
				named := arg.(sql.NamedArg)
				sqlType := "nvarchar(4000)"
				switch named.Value.(type) {
				case []byte:
					sqlType = "varbinary(8000)"
				case int:
					sqlType = "bigint"
				}
				declared += fmt.Sprintf("DECLARE @%s %s;\n", named.Name, sqlType)
			}
			assert.Empty(t, grants(declared+statement), statement)
		}
		assert.NotEmpty(t, grants("SELECT session_id FROM sys.dm_exec_sessions ORDER BY login_time"),
			"the test does not see memory grants")
	})

	t.Run("a sample", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, sessions, err := NewSessionSampler(lab.admin).Read(ctx)
		require.NoError(t, err)
		require.Equal(t, locker.id, sessions[0].ID)
		assert.Equal(t, "Lock", sessions[0].WaitedFor)
		waiting := 0
		for _, s := range sessions {
			if s.WaitCategory == "Memory" {
				waiting++
				assert.Equal(t, sessions[0].BlockerID(), s.RootBlocker)
			}
		}
		assert.Equal(t, 2, waiting)
	})
}

type recordingQueryer struct {
	Queryer
	statements map[string][]any
}

func (r *recordingQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	r.statements[query] = args
	return r.Queryer.QueryContext(ctx, query, args...)
}

func (r *recordingQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	r.statements[query] = args
	return r.Queryer.QueryRowContext(ctx, query, args...)
}
