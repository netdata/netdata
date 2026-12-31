// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"database/sql"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

// queryParallelTasks reads the tasks of parallel queries and, when there are any, the workers of all queries.
//
// The request of a parallel query shows only the wait of the main thread, which waits for the workers, and names no
// blocker when they are blocked. The last wait type of a worker that is not suspended is one that has ended.
const queryParallelTasks = `
SELECT t.worker_address, t.task_address, t.session_id, COALESCE(t.request_id, -1)
FROM sys.dm_os_tasks AS t
WHERE t.exec_context_id > 0 AND t.session_id IS NOT NULL AND t.worker_address IS NOT NULL;

IF @@ROWCOUNT > 0
  SELECT w.worker_address, w.task_address, COALESCE(i.ms_ticks - w.wait_started_ms_ticks, 0),
    CASE WHEN w.state = N'SUSPENDED' THEN w.last_wait_type ELSE N'' END
  FROM sys.dm_os_workers AS w
  CROSS JOIN sys.dm_os_sys_info AS i
  WHERE w.task_address IS NOT NULL;
`

// parallelQueries has the workers of parallel queries.
type parallelQueries struct {
	workers   []parallelWorker
	lockWaits int // tasks of all queries that wait for a lock

	owners map[workerTask]requestID
}

// workerTask is a worker with its task. SQL Server uses both addresses again, but hardly both for another request.
type workerTask struct{ worker, task string }

type requestID struct{ session, request int }

type parallelWorker struct {
	requestID
	task     string
	waitType string // empty when it runs or is ready to
	waitMs   int64
}

func (w parallelWorker) waitsForLock() bool { return isLockWait(w.waitType) }

func isLockWait(waitType string) bool { return strings.HasPrefix(waitType, "LCK_") }

// scans returns the functions for the results of queryParallelTasks.
func (p *parallelQueries) scans() []func(*sql.Rows) error {
	p.owners = make(map[workerTask]requestID)
	return []func(*sql.Rows) error{
		func(rows *sql.Rows) error {
			var t workerTask
			var owner requestID
			if err := rows.Scan(&t.worker, &t.task, &owner.session, &owner.request); err != nil {
				return err
			}
			p.owners[t] = owner
			return nil
		},
		func(rows *sql.Rows) error {
			var t workerTask
			var worker parallelWorker
			if err := rows.Scan(&t.worker, &t.task, &worker.waitMs, &worker.waitType); err != nil {
				return err
			}
			if isLockWait(worker.waitType) {
				p.lockWaits++
			}
			if owner, ok := p.owners[t]; ok {
				worker.requestID, worker.task = owner, t.task
				p.workers = append(p.workers, worker)
			}
			return nil
		},
	}
}

// activities returns what the workers of each query do: a wait type, or waitcategory.CPU. The choice says most about the
// query: the activity that counts in the active sessions chart and, of its wait types, the one that most workers have.
func (p *parallelQueries) activities() map[requestID]string {
	type wait struct {
		requestID
		waitType string
	}
	workers := make(map[wait]int)
	for _, w := range p.workers {
		workers[wait{w.requestID, w.waitType}]++
	}
	first := make(map[requestID]wait)
	for w, count := range workers {
		known, ok := first[w.requestID]
		if !ok || cmp.Or(
			cmp.Compare(waitcategory.ActivityOf(w.waitType), waitcategory.ActivityOf(known.waitType)),
			cmp.Compare(workers[known], count),
			strings.Compare(w.waitType, known.waitType),
		) < 0 {
			first[w.requestID] = w
		}
	}
	activities := make(map[requestID]string, len(first))
	for id, w := range first {
		activities[id] = cmp.Or(w.waitType, waitcategory.CPU)
	}
	return activities
}
