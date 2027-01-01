// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

const (
	// waitForMemory is the wait type of a query that waits for a memory grant.
	waitForMemory = "RESOURCE_SEMAPHORE"

	// memoryHoldersToName is the highest number of sessions in Blocked By that hold memory. All queries that wait in one
	// queue wait for all holders, so their number would multiply.
	memoryHoldersToName = 5
)

// requestWaits is what sys.dm_exec_requests does not tell about a request.
type requestWaits struct {
	blockers     []sessionBlocker // the one that decides the wait and the parent first
	moreBlockers int
	workers      string // what the workers of a parallel query do
}

// readWaits returns what the requests of a read wait for when their rows do not name it:
//   - Several sessions hold the lock.
//   - The workers of a parallel query wait for a lock.
//   - A query waits for memory.
//
// Other waits have no blocker. Of a query that waits for memory to compile, SQL Server names every session that
// compiles, but not how much memory each one holds.
func (r sessionReader) readWaits(ctx context.Context, read *requestsRead) (map[requestKey]requestWaits, error) {
	found := make(map[requestID]requestWaits)
	for id, activity := range read.parallel.activities() {
		found[id] = requestWaits{
			workers: activity,
		}
	}
	locks, err := r.readLockWaits(ctx, read)
	if err != nil {
		return nil, fmt.Errorf("reading waiting tasks: %w", err)
	}
	for id, blockers := range locks {
		waits := found[id]
		waits.blockers = blockers
		found[id] = waits
	}
	if err := r.readMemoryWaits(ctx, read.requests, found); err != nil {
		return nil, fmt.Errorf("reading memory grants: %w", err)
	}
	if len(found) == 0 {
		return nil, nil
	}

	// A session can have started another request with the same ID meanwhile. What was found belongs to a request that ran
	// before and after.
	waits := make(map[requestKey]requestWaits)
	err = forEachRow(ctx, r.db, func(rows *sql.Rows) error {
		var key requestKey
		var start sql.NullTime
		var connection, task []byte
		if err := rows.Scan(&key.session, &key.request, &start, &connection, &task); err != nil {
			return err
		}
		if w, ok := found[key.requestID]; ok {
			key.start, key.connection, key.task = start.Time, string(connection), string(task)
			waits[key] = w
		}
		return nil
	}, queryRequestKeys)
	if err != nil {
		return nil, fmt.Errorf("reading requests again: %w", err)
	}
	return waits, nil
}

const queryRequestKeys = `
SELECT r.session_id, r.request_id, r.start_time, r.connection_id, r.task_address
FROM sys.dm_exec_requests AS r;
`

// The time to read this view grows with the square of the number of tasks that wait for one lock or for memory.
const queryWaitingTasks = `
SELECT w.waiting_task_address, w.session_id, w.blocking_session_id, w.wait_type, w.wait_duration_ms, w.resource_description
FROM sys.dm_os_waiting_tasks AS w
WHERE w.blocking_session_id <> w.session_id AND w.wait_type LIKE N'LCK[_]%';
`

// readLockWaits returns the blockers of queries that wait for a lock, the longest wait first. With too many waits to
// look them up it returns unknownBlocker for each worker of a parallel query.
func (r sessionReader) readLockWaits(ctx context.Context, read *requestsRead) (map[requestID][]sessionBlocker, error) {
	type task struct {
		session int
		address string
	}
	waits := make(map[requestID][]sessionBlocker)
	tasks := make(map[task]requestID)
	for _, w := range read.parallel.workers {
		tasks[task{w.session, w.task}] = w.requestID
		if w.waitsForLock() {
			waits[w.requestID] = append(waits[w.requestID], sessionBlocker{
				sessionID: unknownBlocker,
				wait: sessionWait{
					waitType: w.waitType,
					time:     milliseconds(w.waitMs),
				},
			})
		}
	}
	lookUp := len(waits) > 0 && (r.everyBlocker || read.parallel.lockWaits <= maxLockWaitsToName)
	for _, req := range read.requests {
		if isLockWait(req.wait.waitType) {
			tasks[task{req.sessionID, req.key.task}] = req.key.requestID
			lookUp = lookUp || r.everyBlocker
		}
	}
	if lookUp {
		clear(waits)
		err := forEachRow(ctx, r.db, func(rows *sql.Rows) error {
			var t task
			var blocker sessionBlocker
			var waitType, resource sql.NullString
			var waitMs sql.NullInt64
			if err := rows.Scan(&t.address, &t.session, &blocker.sessionID, &waitType, &waitMs, &resource); err != nil {
				return err
			}
			if id, ok := tasks[t]; ok {
				blocker.wait = sessionWait{
					waitType: waitType.String,
					time:     milliseconds(waitMs.Int64),
					resource: resource.String,
				}
				waits[id] = append(waits[id], blocker)
			}
			return nil
		}, queryWaitingTasks)
		if err != nil {
			return nil, err
		}
	}
	for _, blockers := range waits {
		slices.SortStableFunc(blockers, func(a, b sessionBlocker) int {
			return cmp.Or(cmp.Compare(b.wait.time, a.wait.time), cmp.Compare(a.sessionID, b.sessionID))
		})
	}
	return waits, nil
}

const queryMemoryGrants = `
SELECT g.session_id, COALESCE(g.request_id, 0), COALESCE(g.pool_id, 0), COALESCE(g.resource_semaphore_id, 0),
  COALESCE(g.granted_memory_kb, 0), g.grant_time
FROM sys.dm_exec_query_memory_grants AS g
WHERE g.session_id IS NOT NULL;
`

// readMemoryWaits adds the blockers of the requests that wait for memory: the sessions whose queries hold memory in the
// same queue, the one with the most first. sys.dm_os_waiting_tasks names them as well, but not how much each one holds,
// and it has a row for every holder and every waiter. When no query holds memory, SQL Server itself has none left.
func (r sessionReader) readMemoryWaits(
	ctx context.Context,
	requests []*readRequest,
	found map[requestID]requestWaits,
) error {
	waiting := make(map[requestID]sessionWait)
	for _, req := range requests {
		if req.wait.waitType == waitForMemory {
			waiting[req.key.requestID] = req.wait
		}
	}
	if len(waiting) == 0 {
		return nil
	}

	// Each resource pool has a queue for queries that need little memory and one for the others.
	type queue struct{ pool, semaphore int }
	type holder struct {
		session int
		kb      int64
		since   time.Time
	}
	holding := make(map[queue]map[int]holder)
	waiters := make(map[requestID]queue)
	err := forEachRow(ctx, r.db, func(rows *sql.Rows) error {
		var id requestID
		var in queue
		var kb int64
		var since sql.NullTime
		if err := rows.Scan(&id.session, &id.request, &in.pool, &in.semaphore, &kb, &since); err != nil {
			return err
		}
		if !since.Valid {
			waiters[id] = in
			return nil
		}
		if holding[in] == nil {
			holding[in] = make(map[int]holder)
		}
		h, ok := holding[in][id.session] // it can run several queries
		if !ok || since.Time.Before(h.since) {
			h.since = since.Time
		}
		h.session = id.session
		h.kb += kb
		holding[in][id.session] = h
		return nil
	}, queryMemoryGrants)
	if err != nil {
		return err
	}
	holders := make(map[queue][]holder)
	for in, sessions := range holding {
		// Of equal ones the first is the one that has it for the longest time, so that all samples name the same.
		holders[in] = slices.SortedFunc(maps.Values(sessions), func(a, b holder) int {
			return cmp.Or(cmp.Compare(b.kb, a.kb), a.since.Compare(b.since), cmp.Compare(a.session, b.session))
		})
	}
	for id, wait := range waiting {
		in, ok := waiters[id]
		if !ok {
			continue // it has its memory now
		}
		waits := found[id]
		for _, h := range holders[in] {
			switch {
			case h.session == id.session:
			case len(waits.blockers) < memoryHoldersToName:
				waits.blockers = append(waits.blockers, sessionBlocker{h.session, wait})
			default:
				waits.moreBlockers++
			}
		}
		if len(waits.blockers) > 0 {
			found[id] = waits
		}
	}
	return nil
}

// category returns the kind of the wait, or nothing when there is none.
func (w sessionWait) category() string {
	if w.waitType == "" {
		return ""
	}
	return waitcategory.Of(w.waitType)
}

// waitCategories are the kinds of waits behind a blocker.
type waitCategories map[string]bool

func (c waitCategories) add(category string) {
	if category != "" {
		c[category] = true
	}
}

// addStored adds the value of a stored row, which is empty in rows of earlier versions.
func (c waitCategories) addStored(waitedFor string) {
	for category := range strings.SplitSeq(waitedFor, sessionhistory.WaitedForSeparator) {
		c.add(category)
	}
}

func (c waitCategories) String() string {
	return strings.Join(slices.Sorted(maps.Keys(c)), sessionhistory.WaitedForSeparator)
}

func waitedForColumnMeta() funcapi.ColumnMeta {
	return textColumnMeta(
		"Waited For",
		"What the sessions directly behind the blocker waited for, such as Lock or Memory. Empty when only an earlier "+
			"version of Netdata recorded them.",
	)
}
