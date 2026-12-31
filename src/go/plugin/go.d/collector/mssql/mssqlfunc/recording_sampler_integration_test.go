// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// Needs a server on which nothing else runs. Creates its own database and logins and drops them. Run with MSSQL_DSN of
// a sysadmin login and go test -tags=integration -run TestIntegration_SessionSampler.
func TestIntegration_SessionSampler(t *testing.T) {
	lab := newSessionLab(t)
	permission := lab.info.serverStatePermission()
	granted, refused := lab.newLogin(t), lab.newLogin(t)
	lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", permission, granted.name))
	sampler := NewSessionSampler(granted.db)

	byApp := func(sessions []sessionhistory.Session) map[string]sessionhistory.Session {
		out := make(map[string]sessionhistory.Session)
		for _, s := range sessions {
			out[s.Application] = s
		}
		return out
	}

	t.Run("a chain with an idle root", func(t *testing.T) {
		lab.requireNothingOpen(t)
		root, middle, leaf, idle := lab.open(t, "root"), lab.open(t, "middle"), lab.open(t, "leaf"), lab.open(t, "idle")
		root.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		idle.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 3")
		middle.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 2")
		middle.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, middle)
		leaf.start("UPDATE dbo.t SET v = 3 WHERE id = 2")
		lab.eventually(t, `SELECT COUNT(*) FROM sys.dm_os_waiting_tasks
WHERE session_id = @id AND blocking_session_id <> session_id AND wait_type LIKE 'LCK%' AND wait_duration_ms > 1000`, leaf)

		before := lab.now(t)
		sample, sessions, err := sampler.Read(t.Context())
		require.NoError(t, err)
		assert.WithinRange(t, sample.ServerTime, before.Add(-time.Millisecond), lab.now(t))
		assert.NotEmpty(t, sample.Server.Name)
		assert.NotEmpty(t, sample.Server.Start)
		blocked, _ := lab.blockedSessions(t, lab.admin)
		assert.Equal(t, blocked, sample.BlockedSessions, "the chart counts the same sessions")

		got := byApp(sessions)
		require.Equal(t, root.id, sessions[0].ID, "the top of the tree goes first")
		top := got["root"]
		assert.Equal(t, sessionhistory.HeadSession, top.Head)
		assert.Equal(t, 2, top.BlockedSessions)
		assert.Greater(t, top.LongestWait, time.Second)
		assert.Equal(t, "sleeping", top.Status)
		assert.Contains(t, top.Query, "UPDATE dbo.t SET v = 1 WHERE id = 1")
		assert.Equal(t, lab.login, top.Login)
		assert.NotZero(t, top.TransactionID)
		assert.WithinDuration(t, before, top.TransactionStart, time.Minute)
		assert.WithinDuration(t, before, top.LoginTime, time.Minute)
		for app, want := range map[string]struct {
			role, blockedBy string
		}{
			"middle": {sessionhistory.RoleBlockedBlocking, root.spid()},
			"leaf":   {sessionhistory.RoleBlocked, middle.spid()},
		} {
			s := got[app]
			assert.Equal(t, want.role, s.Role, app)
			assert.Equal(t, want.blockedBy, s.BlockedBy, app)
			assert.Equal(t, "Lock", s.WaitCategory, app)
			assert.Equal(t, sessions[0].BlockerID(), s.RootBlocker, app)
			require.NotNil(t, s.Root, app)
			assert.Equal(t, root.id, s.Root.Session, app)
			assert.Equal(t, "root", s.Root.Application, app)
		}
		assert.NotContains(t, got, "idle", "an idle transaction that blocks nobody is not history")
	})

	t.Run("a blocked parallel query", func(t *testing.T) {
		lab.requireNothingOpen(t)
		holder, reader := lab.open(t, "holder"), lab.open(t, "parallel")
		holder.exec("BEGIN TRAN; UPDATE dbo.big SET v = 2 WHERE id = 150000")
		reader.start(`SELECT pad, SUM(CAST(v AS bigint)) FROM dbo.big GROUP BY pad
OPTION (MAXDOP 4, USE HINT('ENABLE_PARALLEL_PLAN_PREFERENCE'))`)
		lab.waitBlocked(t, reader)

		var got map[string]sessionhistory.Session
		require.Eventually(t, func() bool {
			_, sessions, err := sampler.Read(t.Context())
			got = byApp(sessions)
			return err == nil && got["parallel"].WorkerActivity == "LCK_M_S"
		}, 15*time.Second, 50*time.Millisecond, "the other workers read what is not locked, and then wait for this one")
		assert.Equal(t, sessionhistory.HeadSession, got["holder"].Head)
		assert.Equal(t, holder.spid(), got["parallel"].BlockedBy)

		// The same query as a sample treats it when hundreds of sessions wait.
		another := lab.open(t, "another")
		another.start("UPDATE dbo.big SET v = 3 WHERE id = 150000")
		lab.waitBlocked(t, another)
		rows, err := sessionReader{
			db:           granted.db,
			server:       lab.info,
			maxLockWaits: 1,
		}.readSessions(t.Context(), false)
		require.NoError(t, err)
		tree, err := linkBlockingTree(t.Context(), rows)
		require.NoError(t, err)
		var heads []string
		sampled, _ := newSampledSessions(rows, tree)
		for _, s := range sampled {
			if s.head != "" {
				heads = append(heads, fmt.Sprintf("%s: %s, %s", s.row.session.application, s.head, s.row.wait.waitType))
			}
		}
		assert.Contains(t, heads, "parallel: unknown session, LCK_M_S")
	})

	t.Run("a parallel query that uses the CPU", func(t *testing.T) {
		lab.requireNothingOpen(t)
		parallel, serial := lab.open(t, "parallel"), lab.open(t, "serial")
		for session, hint := range map[*labSession]string{
			parallel: "MAXDOP 4, USE HINT('ENABLE_PARALLEL_PLAN_PREFERENCE')",
			serial:   "MAXDOP 1",
		} {
			session.start(`SELECT SUM(CAST(CHECKSUM(a.pad, b.id) AS bigint)) FROM dbo.big AS a CROSS JOIN dbo.big AS b
OPTION (` + hint + ")")
			lab.eventually(t, "SELECT COUNT(*) FROM sys.dm_exec_requests WHERE session_id = @id AND cpu_time > 500", session)
		}

		_, sessions, err := sampler.Read(t.Context())
		require.NoError(t, err)
		got := byApp(sessions)
		assert.Equal(t, "Parallelism", got["parallel"].WaitCategory)
		assert.Equal(t, "CPU", got["parallel"].WorkerActivity)
		require.Contains(t, got, "serial")
		assert.Empty(t, got["serial"].WorkerActivity)
	})

	t.Run("a login without the grant", func(t *testing.T) {
		_, _, err := NewSessionSampler(refused.db).Read(t.Context())
		require.Error(t, err)
		reason, _ := ReadFailure(err)
		assert.Equal(t, "the login has no permission", reason)
	})
}
