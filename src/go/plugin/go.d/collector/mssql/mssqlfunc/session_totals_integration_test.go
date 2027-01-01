// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Needs a server on which nothing else runs. Creates its own database and drops it. Run with
// MSSQL_DSN of a sysadmin login and go test -tags=integration -run TestIntegration_SessionTotals.
func TestIntegration_SessionTotals(t *testing.T) {
	lab := newSessionLab(t)

	t.Run("a block and its transaction", func(t *testing.T) {
		lab.requireNothingOpen(t)
		holder, waiter := lab.open(t, "holder"), lab.open(t, "waiter")
		holder.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		time.Sleep(2 * time.Second) // so that the transaction is older than the wait
		waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, waiter)

		blocked, wait := lab.blockedSessions(t, lab.admin)
		age := lab.oldestTransaction(t)
		assert.Equal(t, 1, blocked)
		assert.Positive(t, wait)
		assert.Greater(t, age, wait)

		time.Sleep(2 * time.Second)
		_, laterWait := lab.blockedSessions(t, lab.admin)
		assert.InDelta(t, wait+2*time.Second, laterWait, float64(time.Second))
		assert.InDelta(t, age+2*time.Second, lab.oldestTransaction(t), float64(time.Second))

		holder.exec("ROLLBACK")
		lab.requireNothingOpen(t)
	})

	t.Run("a transaction that waits for nothing", func(t *testing.T) {
		lab.requireNothingOpen(t)
		lab.open(t, "idle").exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		time.Sleep(1100 * time.Millisecond)
		assert.Positive(t, lab.oldestTransaction(t))
		blocked, wait := lab.blockedSessions(t, lab.admin)
		assert.Zero(t, blocked)
		assert.Zero(t, wait)
	})

	// SQL Server 2022 takes a second or more for the first use of a named time zone, also after this command.
	t.Run("a transaction on a server that has just started", func(t *testing.T) {
		lab.open(t, "idle").exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		lab.run(t, "DBCC FREESYSTEMCACHE('ALL') WITH NO_INFOMSGS")
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		_, err := ReadOldestTransaction(ctx, lab.admin)
		assert.NoError(t, err)
	})

	t.Run("a running query without a transaction", func(t *testing.T) {
		lab.requireNothingOpen(t)
		reader := lab.open(t, "reader")
		reader.start("SELECT COUNT(*) FROM dbo.big; WAITFOR DELAY '00:01:00'")
		lab.waitForDelay(t, reader)
		time.Sleep(1100 * time.Millisecond)
		assert.Zero(t, lab.oldestTransaction(t))
	})

	t.Run("restricted logins", func(t *testing.T) {
		permission := lab.info.serverStatePermission()
		granted, refused := lab.newLogin(t), lab.newLogin(t)
		lab.exec(t, fmt.Sprintf("USE master; GRANT %s TO [%s]", permission, granted.name))
		_, err := ReadSessionActivity(t.Context(), granted.db)
		assert.NoError(t, err)
		_, err = ReadOldestTransaction(t.Context(), granted.db)
		assert.NoError(t, err)
		_, err = ReadSessionActivity(t.Context(), refused.db)
		assert.ErrorContains(t, err, permission+" permission was denied")
		_, err = ReadOldestTransaction(t.Context(), refused.db)
		assert.ErrorContains(t, err, permission+" permission was denied")
	})

	t.Run("active sessions", func(t *testing.T) {
		lab.requireNothingOpen(t)
		holder, waiter := lab.open(t, "holder"), lab.open(t, "waiter")
		holder.exec("BEGIN TRAN; UPDATE dbo.t SET v = 1 WHERE id = 1")
		waiter.start("UPDATE dbo.t SET v = 2 WHERE id = 1")
		lab.waitBlocked(t, waiter)
		activity, err := ReadSessionActivity(t.Context(), lab.admin)
		require.NoError(t, err)
		assert.Equal(t, waitcategory.ActivityLock, activity.Requests[waiter.id])
		assert.NotContains(t, activity.Requests, holder.id, "it runs nothing")
		var own, system int
		require.NoError(t, lab.admin.QueryRowContext(
			t.Context(),
			"SELECT @@SPID, (SELECT MIN(session_id) FROM sys.dm_exec_requests AS r WHERE r.session_id < 50)",
		).Scan(&own, &system))
		assert.NotContains(t, activity.Requests, own)
		assert.NotContains(t, activity.Requests, system)
		holder.exec("ROLLBACK")
	})

	// The blocker IDs that a test cannot cause go through the statement as rows of the view.
	t.Run("blocker IDs", func(t *testing.T) {
		// No real session has this number. The statement leaves out its own session and those of the system.
		const session, view = 30_000, "sys.dm_exec_requests AS r"
		require.Equal(t, 1, strings.Count(QuerySessionActivity, view))
		for blocker, blocks := range map[string]bool{
			"60": true, "-2": true, "-3": true, "-4": true,
			"-5": false, "30000": false, "0": false, "NULL": false,
		} {
			var id sql.NullInt64
			activity, err := ReadSessionActivity(t.Context(), replacingQueryer{
				Queryer: lab.admin,
				old:     view,
				new: fmt.Sprintf("(VALUES (%d, %s, 1500, N'LCK_M_S')) "+
					"AS r(session_id, blocking_session_id, wait_time, wait_type)", session, blocker),
			})
			require.NoError(t, err)
			require.NoError(t, lab.admin.QueryRowContext(t.Context(), "SELECT CAST("+blocker+" AS int)").Scan(&id))
			reported := sessionBlocker{
				sessionID: int(id.Int64),
			}
			listed := len(orderBlockers(session, reported, nil, nil)) > 0
			assert.Equal(t, blocks, activity.Blocked == 1, "the total with blocker %s", blocker)
			assert.Equal(t, blocks, activity.LongestWait == 1500*time.Millisecond, "the wait with blocker %s", blocker)
			assert.Equal(t, blocks, listed, "running queries with blocker %s", blocker)
		}
	})
}

// replacingQueryer changes a statement before it sends it.
type replacingQueryer struct {
	Queryer
	old, new string
}

func (q replacingQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return q.Queryer.QueryContext(ctx, strings.Replace(query, q.old, q.new, 1), args...)
}

// requireNothingOpen waits for the transactions of earlier tests to end.
func (l *sessionLab) requireNothingOpen(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		blocked, wait := l.blockedSessions(t, l.admin)
		return blocked == 0 && wait == 0 && l.oldestTransaction(t) == 0
	}, 15*time.Second, 50*time.Millisecond, "the server has other blocked sessions or open transactions")
}

func (l *sessionLab) blockedSessions(t *testing.T, db Queryer) (int, time.Duration) {
	t.Helper()
	activity, err := ReadSessionActivity(t.Context(), db)
	require.NoError(t, err)
	return activity.Blocked, activity.LongestWait
}

func (l *sessionLab) oldestTransaction(t *testing.T) time.Duration {
	t.Helper()
	age, err := ReadOldestTransaction(t.Context(), l.admin)
	require.NoError(t, err)
	return age
}

// requireSameBlockedSessions compares the total with the rows that name a blocker, and returns
// it. The listed sessions must be among them.
func (l *sessionLab) requireSameBlockedSessions(t *testing.T, rows *labRows, sessions ...*labSession) int {
	t.Helper()
	listed := make(map[any]bool)
	for _, row := range rows.byID {
		if row["Blocked By"] != nil {
			listed[row["Session"]] = true
		}
	}
	for _, session := range sessions {
		require.True(t, listed[session.id], "%s is not blocked", session.app)
	}
	blocked, wait := l.blockedSessions(t, l.admin)
	require.Equal(t, len(listed), blocked)
	require.Positive(t, wait)
	return blocked
}
