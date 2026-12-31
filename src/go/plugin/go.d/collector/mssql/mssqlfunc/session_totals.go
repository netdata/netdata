// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// Metric collection reads totals of what the Running Queries Function lists. The reads are here to keep one rule for
// both.
//
// A query that sorts, groups or uses a hash join waits for a memory grant when SQL Server is short of memory, which is
// when these totals matter most. The statements therefore only list rows, and the joins are done here.

const querySystemSessions = `
SELECT session_id FROM sys.dm_exec_sessions WHERE is_user_process = 0;
`

// QuerySessionActivity reads the system sessions, the requests, the tasks of parallel queries and their workers.
//
// The request of a parallel query shows only the wait of the coordinator, and names no blocker when the query is
// blocked, so its workers count too. sys.dm_os_waiting_tasks names the blocker of a worker, but the time to read it
// grows with the square of the number of tasks that wait for one lock: with hundreds of them it is too slow to read on
// every collection.
const QuerySessionActivity = `
SET NOCOUNT ON;` + querySystemSessions + `
SELECT r.session_id, COALESCE(r.blocking_session_id, 0), CAST(r.wait_time AS bigint), COALESCE(r.wait_type, N'')
FROM sys.dm_exec_requests AS r
WHERE r.session_id <> @@SPID;

SELECT t.worker_address, t.task_address, t.session_id
FROM sys.dm_os_tasks AS t
WHERE t.exec_context_id > 0 AND t.session_id IS NOT NULL AND t.worker_address IS NOT NULL;

IF @@ROWCOUNT > 0
  SELECT w.worker_address, w.task_address, COALESCE(i.ms_ticks - w.wait_started_ms_ticks, 0),
    CASE WHEN w.state = N'SUSPENDED' THEN w.last_wait_type ELSE N'' END
  FROM sys.dm_os_workers AS w
  CROSS JOIN sys.dm_os_sys_info AS i
  WHERE w.task_address IS NOT NULL;
`

// SessionActivity is what the sessions of a server do at one moment.
type SessionActivity struct {
	Blocked     int           // sessions that wait for another one, by the rule of orderBlockers
	LongestWait time.Duration // the longest of these waits
	// Requests has the user sessions that run a request. A session counts as what its busiest task does.
	Requests map[int]waitcategory.Activity
}

// ReadSessionActivity reads what the sessions do, except the session of db itself.
func ReadSessionActivity(ctx context.Context, db Queryer) (SessionActivity, error) {
	activity := SessionActivity{Requests: make(map[int]waitcategory.Activity)}
	blocked := make(map[int]bool)
	block := func(session int, waitMs int64) {
		blocked[session] = true
		// A wait can start after the server read its clock for this statement.
		activity.LongestWait = max(activity.LongestWait, milliseconds(waitMs))
	}

	system := make(map[int]bool)
	// SQL Server uses the addresses of a worker and a task again, but hardly both for another session.
	type parallelTask struct{ worker, task string }
	sessions := make(map[parallelTask]int)

	err := forEachResult(ctx, db, QuerySessionActivity,
		scanSessionIDs(system),
		func(rows *sql.Rows) error {
			var session, blocker int
			var waitMs int64
			var waitType string
			if err := rows.Scan(&session, &blocker, &waitMs, &waitType); err != nil {
				return err
			}
			if isBlocker(blocker, session) {
				block(session, waitMs)
			}
			if !system[session] {
				activity.add(session, waitType)
			}
			return nil
		},
		func(rows *sql.Rows) error {
			var t parallelTask
			var session int
			if err := rows.Scan(&t.worker, &t.task, &session); err != nil {
				return err
			}
			sessions[t] = session
			return nil
		},
		func(rows *sql.Rows) error {
			var t parallelTask
			var waitMs int64
			var waitType string
			if err := rows.Scan(&t.worker, &t.task, &waitMs, &waitType); err != nil {
				return err
			}
			session, ok := sessions[t]
			if !ok {
				return nil
			}
			if strings.HasPrefix(waitType, "LCK_") {
				block(session, waitMs)
			}
			if _, ok := activity.Requests[session]; ok {
				activity.add(session, waitType)
			}
			return nil
		},
	)
	if err != nil {
		return SessionActivity{}, err
	}
	activity.Blocked = len(blocked)
	return activity, nil
}

func (a *SessionActivity) add(session int, waitType string) {
	activity := waitcategory.ActivityOf(waitType)
	if previous, ok := a.Requests[session]; ok {
		activity = min(activity, previous)
	}
	a.Requests[session] = activity
}

// QueryOldestTransaction reads the system sessions, the transactions of all sessions, and the start of all transactions
// with the time of the server. A statement that runs outside an explicit transaction is listed only when it changes
// data, so the reads of Netdata are not.
//
// Both times are local, so the age is off by the size of a clock change during the transaction.
// AT TIME ZONE would be exact, but its first use after a server start takes seconds of CPU time.
const QueryOldestTransaction = `
SET NOCOUNT ON;` + querySystemSessions + `
SELECT session_id, transaction_id
FROM sys.dm_tran_session_transactions
WHERE session_id <> @@SPID;

IF @@ROWCOUNT > 0
  SELECT transaction_id, transaction_begin_time, GETDATE()
  FROM sys.dm_tran_active_transactions;
`

// ReadOldestTransaction returns the age of the oldest open transaction of a user session, or 0 when there is none.
func ReadOldestTransaction(ctx context.Context, db Queryer) (time.Duration, error) {
	system := make(map[int]bool)
	open := make(map[int64]bool) // transactions of user sessions
	var oldest time.Duration
	err := forEachResult(ctx, db, QueryOldestTransaction,
		scanSessionIDs(system),
		func(rows *sql.Rows) error {
			var session int
			var transaction int64
			if err := rows.Scan(&session, &transaction); err != nil {
				return err
			}
			if !system[session] {
				open[transaction] = true
			}
			return nil
		},
		func(rows *sql.Rows) error {
			var transaction int64
			var started sql.NullTime
			var now time.Time
			if err := rows.Scan(&transaction, &started, &now); err != nil {
				return err
			}
			if open[transaction] && started.Valid {
				oldest = max(oldest, now.Sub(started.Time))
			}
			return nil
		},
	)
	if err != nil {
		return 0, err
	}
	return oldest.Truncate(time.Second), nil
}

func scanSessionIDs(ids map[int]bool) func(*sql.Rows) error {
	return func(rows *sql.Rows) error {
		var id int
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids[id] = true
		return nil
	}
}
