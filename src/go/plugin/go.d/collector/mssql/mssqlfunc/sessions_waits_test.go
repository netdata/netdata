// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"database/sql/driver"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

func TestSessionReader_LockWaits(t *testing.T) {
	serial := fixtureRequest{
		id: 57, status: "suspended", command: "UPDATE", blockedBy: 60, waitType: "LCK_M_X", waitMs: 5000,
		task: []byte("serial"),
	}
	parallel := fixtureRequest{
		id: 58, status: "suspended", command: "SELECT", waitType: "CXCONSUMER", waitMs: 4000, task: []byte("main"),
	}
	waits := func(task string, session, blocker, ms int) []driver.Value {
		return []driver.Value{[]byte(task), session, blocker, "LCK_M_X", ms, "KEY: 1"}
	}
	tests := map[string]struct {
		everyBlocker bool
		requests     []fixtureRequest
		workers      []fixtureWorker
		waits        [][]driver.Value
		notFound     bool
		want         map[int]string // Blocked By
	}{
		"every session that holds the lock": {
			everyBlocker: true,
			requests:     []fixtureRequest{serial},
			waits: [][]driver.Value{
				waits("serial", 57, 62, 5000),
				waits("serial", 57, 61, 5000),
				waits("serial", 57, 60, 5000),
			},
			want: map[int]string{57: "60, 61, 62"},
		},
		"a sample has the reported one": {
			requests: []fixtureRequest{serial},
			want:     map[int]string{57: "60"},
		},
		"a sample asks because of a parallel query": {
			requests: []fixtureRequest{serial, parallel},
			workers:  []fixtureWorker{{"worker", 58, 0, "LCK_M_X", 4000}},
			waits: [][]driver.Value{
				waits("serial", 57, 60, 5000),
				waits("serial", 57, 61, 5000),
				waits("worker", 58, 62, 4000),
			},
			want: map[int]string{57: "60, 61", 58: "62"},
		},
		"a wait of another task": {
			everyBlocker: true,
			requests:     []fixtureRequest{serial},
			waits:        [][]driver.Value{waits("other", 57, 61, 5000), waits("serial", 59, 62, 5000)},
			notFound:     true,
			want:         map[int]string{57: "60"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := sessionFixture{
				workers:       test.workers,
				waits:         test.waits,
				notAskedLater: test.notFound,
			}
			for _, r := range test.requests {
				fixture.requests = append(fixture.requests, r.values())
			}
			for id := 57; id <= 62; id++ {
				fixture.sessions = append(fixture.sessions, fixtureSession(id, true, "app", 0))
			}
			db, mock := newMockDB(t)
			fixture.expect(mock)

			rows, err := (sessionReader{
				db:           db,
				everyBlocker: test.everyBlocker,
			}).readSessions(t.Context(), false)
			require.NoError(t, err)
			got := make(map[int]string)
			for _, row := range rows {
				if len(row.blockers) > 0 {
					got[row.sessionID] = row.blockedBy()
				}
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestSessionReader_MemoryWaits(t *testing.T) {
	const (
		small = 1 // the queue for queries that need little memory
		large = 0
	)
	type grant struct {
		session, request int
		pool, queue      int
		kb               int
		held             time.Duration // zero for a query that waits
	}
	holds := func(session, kb int, held time.Duration) grant {
		return grant{
			session: session,
			pool:    2,
			queue:   large,
			kb:      kb,
			held:    held,
		}
	}
	waits := func(session int) grant {
		return grant{
			session: session,
			pool:    2,
			queue:   large,
		}
	}
	waiter := func(id int) fixtureRequest {
		return fixtureRequest{
			id:       id,
			status:   "suspended",
			command:  "SELECT",
			waitType: "RESOURCE_SEMAPHORE",
			waitMs:   7000,
		}
	}
	tests := map[string]struct {
		requests []fixtureRequest
		grants   []grant
		// replaced sessions logged in after the first read. The numbers belonged to other ones before.
		replaced []int
		// noBlockers is for grants that name no blocker. Then the requests are not read again.
		noBlockers bool
		want       map[int]string // Blocked By and the wait of each session that waits
	}{
		"the largest holder first": {
			requests: []fixtureRequest{waiter(51), waiter(52)},
			grants: []grant{
				holds(60, 1024, time.Hour),
				holds(61, 400_000, time.Second),
				holds(62, 90_000, time.Minute),
				waits(51),
				waits(52),
			},
			want: map[int]string{
				51: "61, 62, 60: RESOURCE_SEMAPHORE 7s",
				52: "61, 62, 60: RESOURCE_SEMAPHORE 7s",
			},
		},
		"of equal holders the one that has it for the longest time": {
			requests: []fixtureRequest{waiter(51)},
			grants: []grant{
				holds(60, 1024, time.Second),
				holds(63, 1024, time.Minute),
				holds(62, 1024, time.Minute),
				waits(51),
			},
			want: map[int]string{51: "62, 63, 60: RESOURCE_SEMAPHORE 7s"},
		},
		"the queries of a session count together": {
			requests: []fixtureRequest{waiter(51)},
			grants: []grant{
				holds(60, 3000, time.Second),
				{session: 61, request: 1, pool: 2, queue: large, kb: 2000, held: time.Second},
				{session: 61, request: 2, pool: 2, queue: large, kb: 2000, held: time.Second},
				waits(51),
			},
			want: map[int]string{51: "61, 60: RESOURCE_SEMAPHORE 7s"},
		},
		"each queue has its own holders": {
			requests: []fixtureRequest{waiter(51), waiter(52)},
			grants: []grant{
				{session: 60, pool: 2, queue: small, kb: 4000, held: time.Second},
				{session: 61, pool: 256, queue: large, kb: 900_000, held: time.Second},
				holds(62, 5000, time.Second),
				waits(51),
				{session: 52, pool: 2, queue: small},
			},
			want: map[int]string{
				51: "62: RESOURCE_SEMAPHORE 7s",
				52: "60: RESOURCE_SEMAPHORE 7s",
			},
		},
		"a request that is not the first of its session": {
			requests: []fixtureRequest{
				{id: 51, request: 1, status: "suspended", command: "SELECT", waitType: "RESOURCE_SEMAPHORE", waitMs: 7000},
			},
			grants: []grant{
				holds(60, 5000, time.Second),
				{session: 61, pool: 2, queue: small, kb: 1000, held: time.Second},
				{session: 51, request: 1, pool: 2, queue: small},
				waits(51),
			},
			want: map[int]string{51: "61: RESOURCE_SEMAPHORE 7s"},
		},
		"more holders than names": {
			requests: []fixtureRequest{waiter(51)},
			grants: []grant{
				holds(60, 1000, time.Second), holds(61, 2000, time.Second), holds(62, 3000, time.Second),
				holds(63, 4000, time.Second), holds(64, 5000, time.Second), holds(65, 6000, time.Second),
				holds(66, 7000, time.Second), waits(51),
			},
			want: map[int]string{51: "66, 65, 64, 63, 62 and 2 more: RESOURCE_SEMAPHORE 7s"},
		},
		"a session does not wait for its own memory": {
			requests: []fixtureRequest{waiter(51)},
			grants: []grant{
				{session: 51, request: 1, pool: 2, queue: large, kb: 9000, held: time.Second},
				holds(60, 1000, time.Second), holds(61, 2000, time.Second), holds(62, 3000, time.Second),
				holds(63, 4000, time.Second), holds(64, 5000, time.Second), holds(65, 6000, time.Second),
				waits(51),
			},
			want: map[int]string{51: "65, 64, 63, 62, 61 and 1 more: RESOURCE_SEMAPHORE 7s"},
		},
		"no query holds memory": {
			requests:   []fixtureRequest{waiter(51)},
			grants:     []grant{waits(51)},
			noBlockers: true,
			want:       map[int]string{51: ": RESOURCE_SEMAPHORE 7s"},
		},
		"the query got its memory between the reads": {
			requests:   []fixtureRequest{waiter(51)},
			grants:     []grant{holds(51, 5000, time.Millisecond), holds(60, 9000, time.Second)},
			noBlockers: true,
			want:       map[int]string{51: ": RESOURCE_SEMAPHORE 7s"},
		},
		"the number of a holder belongs to another login now": {
			requests: []fixtureRequest{waiter(51)},
			grants:   []grant{holds(60, 9000, time.Second), holds(61, 5000, time.Second), waits(51)},
			replaced: []int{60},
			want:     map[int]string{51: "61: RESOURCE_SEMAPHORE 7s"},
		},
		"the holder waits for a lock": {
			requests: []fixtureRequest{
				waiter(51),
				{id: 60, status: "suspended", command: "SELECT", waitType: "LCK_M_S", waitMs: 9000, blockedBy: 70},
			},
			grants: []grant{holds(60, 9000, time.Second), waits(51)},
			want: map[int]string{
				51: "60: RESOURCE_SEMAPHORE 7s",
				60: "70: LCK_M_S 9s",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := sessionFixture{
				notAskedLater: test.noBlockers,
			}
			sessions := make(map[int]bool)
			for _, r := range test.requests {
				fixture.requests = append(fixture.requests, r.values())
				sessions[r.id] = true
				if blocker, ok := r.blockedBy.(int); ok {
					sessions[blocker] = true
				}
			}
			for _, g := range test.grants {
				granted := any(nil)
				if g.held > 0 {
					granted = localAgo(g.held)
				}
				fixture.grants = append(
					fixture.grants,
					[]driver.Value{g.session, g.request, g.pool, g.queue, g.kb, granted},
				)
				sessions[g.session] = true
			}
			for _, id := range slices.Sorted(maps.Keys(sessions)) {
				session := fixtureSession(id, true, "app", 0)
				if slices.Contains(test.replaced, id) {
					session[6] = localAgo(0)
				}
				fixture.sessions = append(fixture.sessions, session)
			}
			db, mock := newMockDB(t)
			fixture.expect(mock)

			rows, err := (sessionReader{
				db: db,
			}).readSessions(t.Context(), false)
			require.NoError(t, err)
			got := make(map[int]string)
			for _, row := range rows {
				if row.wait.waitType != "" {
					got[row.sessionID] = fmt.Sprintf("%s: %s %s", row.blockedBy(), row.wait.waitType, row.wait.time)
				}
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestNewSampledSessions_WaitedFor(t *testing.T) {
	const lock, memory, latch = "LCK_M_X", "RESOURCE_SEMAPHORE", "PAGELATCH_EX"
	type waiter struct {
		id, blocker int
		waitType    string
	}
	tests := map[string]struct {
		waiters []waiter
		want    map[int]string // of the rows at the top of a tree
	}{
		"one kind": {
			waiters: []waiter{{51, 50, lock}, {52, 50, lock}},
			want:    map[int]string{50: "Lock"},
		},
		"several kinds": {
			waiters: []waiter{{51, 50, memory}, {52, 50, lock}, {53, 50, latch}},
			want:    map[int]string{50: "Buffer Latch, Lock, Memory"},
		},
		"who waits for another waiter does not count": {
			waiters: []waiter{{51, 50, memory}, {52, 51, lock}},
			want:    map[int]string{50: "Memory"},
		},
		"a blocker that is not a session": {
			waiters: []waiter{{51, -2, lock}, {52, 51, memory}},
			want:    map[int]string{51: "Lock"},
		},
		"all sessions of a circle": {
			waiters: []waiter{{51, 53, lock}, {52, 51, latch}, {53, 52, memory}},
			want:    map[int]string{51: "Buffer Latch, Lock, Memory"},
		},
		"who waits for a session of a circle": {
			waiters: []waiter{{51, 52, lock}, {52, 51, lock}, {53, 51, memory}, {54, 52, memory}},
			want:    map[int]string{51: "Lock, Memory"},
		},
		"who waits for another waiter behind a circle does not count": {
			waiters: []waiter{{51, 52, lock}, {52, 51, lock}, {53, 51, lock}, {54, 53, memory}, {55, 52, lock}, {56, 55, latch}},
			want:    map[int]string{51: "Lock"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			rows := []*sessionRow{{sessionID: 50, session: &sessionInfo{}}}
			for _, w := range test.waiters {
				wait := sessionWait{
					waitType: w.waitType,
				}
				rows = append(rows, &sessionRow{
					sessionID: w.id,
					session:   &sessionInfo{},
					wait:      wait,
					blockers:  []sessionBlocker{{w.blocker, wait}},
				})
			}
			tree, err := linkBlockingTree(t.Context(), rows)
			require.NoError(t, err)
			sampled, _ := newSampledSessions(rows, tree)
			got := make(map[int]string)
			for _, s := range sampled {
				session := s.session()
				assert.Equal(t, session.Head != "", session.WaitedFor != "", "session %d", session.ID)
				if session.Head != "" {
					got[session.ID] = session.WaitedFor
				}
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestBlockingHistory_WaitedFor(t *testing.T) {
	tests := map[string]struct {
		samples []string
		want    any
	}{
		"kinds of several samples":           {[]string{"Memory", "Lock", "Lock, Memory"}, "Lock, Memory"},
		"one sample of an earlier version":   {[]string{"", "Memory"}, "Memory"},
		"only samples of an earlier version": {[]string{"", ""}, nil},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newWaitsHistory(t)
			for i, waitedFor := range test.samples {
				head := rootBlocker(51, 1, time.Second, "shop")
				head.WaitedFor = waitedFor
				h.blockers(i*10, i*10+10, sessionhistory.SourceAgent, head)
			}
			for _, view := range []string{blockingByBlocker, blockingByApplication} {
				rows := tableRows(
					t,
					h.blocking(0, 10*len(test.samples), map[string]string{paramBlockingView: view}),
					"Waited For",
				)
				assert.Equal(t, [][]any{{test.want}}, rows, view)
			}
		})
	}
}
