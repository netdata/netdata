// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

// Metric collection reads totals of what the Running Queries Function lists. The statements are
// here to keep one rule for both.

// QueryBlockedSessions reads the number of sessions that wait for another one, and the longest
// of these waits in milliseconds. It applies the rule of orderBlockers.
//
// The request of a blocked parallel query names no blocker, so its workers count when they wait
// for a lock. sys.dm_os_waiting_tasks names the blocker of a worker, but the time to read it grows
// with the square of the number of tasks that wait for one lock: with hundreds of them it is too
// slow to read on every collection.
const QueryBlockedSessions = `
SELECT COUNT(DISTINCT b.session_id), COALESCE(MAX(b.wait_ms), 0)
FROM (
  SELECT r.session_id, CAST(r.wait_time AS bigint) AS wait_ms
  FROM sys.dm_exec_requests AS r
  WHERE r.blocking_session_id NOT IN (0, -5) AND r.blocking_session_id <> r.session_id
  UNION ALL
  SELECT t.session_id, i.ms_ticks - w.wait_started_ms_ticks
  FROM sys.dm_os_tasks AS t
  INNER HASH JOIN sys.dm_os_workers AS w ON w.worker_address = t.worker_address
  CROSS JOIN sys.dm_os_sys_info AS i
  WHERE t.exec_context_id > 0 AND w.state = N'SUSPENDED' AND w.last_wait_type LIKE N'LCK[_]%'
) AS b;
`

// QueryOldestTransaction reads the age in seconds of the oldest open transaction of a user session,
// or 0 when there is none. A statement that runs outside an explicit transaction is listed only when
// it changes data, so the reads of Netdata are not.
//
// Both times are local, so the age is off by the size of a clock change during the transaction.
// AT TIME ZONE would be exact, but its first use after a server start takes seconds of CPU time.
const QueryOldestTransaction = `
SELECT COALESCE(DATEDIFF(second, MIN(a.transaction_begin_time), GETDATE()), 0)
FROM sys.dm_tran_session_transactions AS t
INNER HASH JOIN sys.dm_tran_active_transactions AS a ON a.transaction_id = t.transaction_id
INNER HASH JOIN sys.dm_exec_sessions AS s ON s.session_id = t.session_id
WHERE s.is_user_process = 1 AND s.session_id <> @@SPID;
`
