// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"crypto/rand"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

func TestSessionSampler_Read(t *testing.T) {
	waiter := func(id, blockedBy, waitMs int) []driver.Value {
		return fixtureRequest{
			id:        id,
			status:    "suspended",
			command:   "UPDATE",
			blockedBy: blockedBy,
			waitType:  "LCK_M_X",
			waitMs:    waitMs,
		}.values()
	}
	running := func(id int, seconds int) []driver.Value {
		return fixtureRequest{
			id:      id,
			status:  "running",
			command: "SELECT",
			started: time.Duration(seconds) * time.Second,
		}.values()
	}
	parallel := fixtureRequest{
		id:       70,
		status:   "suspended",
		command:  "SELECT",
		waitType: "CXCONSUMER",
		waitMs:   100,
	}.values()
	sessions := func(ids ...int) [][]driver.Value {
		var out [][]driver.Value
		for _, id := range ids {
			out = append(out, fixtureSession(id, true, fmt.Sprintf("app%d", id), 1))
		}
		return out
	}

	tests := map[string]struct {
		sessionFixture
		// want has a line for each row: ID, role, head, blocker, root, blocked sessions, longest wait.
		want    []string
		blocked int
	}{
		"nothing runs": {},
		"an idle session blocks a chain": {
			sessionFixture: sessionFixture{
				requests: [][]driver.Value{
					waiter(51, 50, 9000),
					waiter(52, 51, 12000),
					waiter(53, 50, 1000),
					running(54, 5),
					running(55, 60),
				},
				sessions: sessions(50, 51, 52, 53, 54, 55),
			},
			want: []string{
				"50 root blocker|session|||3|12s",
				"51 blocked and blocking||50|50|1|0s",
				"52 blocked||51|50|0|0s",
				"53 blocked||50|50|0|0s",
				"55 running||||0|0s",
				"54 running||||0|0s",
			},
			blocked: 3,
		},
		"blockers without a session": {
			sessionFixture: sessionFixture{
				requests: [][]driver.Value{
					waiter(51, -2, 100),
					waiter(52, 51, 200),
					waiter(53, -3, 300),
					waiter(54, -4, 400),
				},
				sessions: sessions(51, 52, 53, 54),
			},
			want: []string{
				"51 blocked and blocking|distributed transaction|orphaned distributed transaction (-2)||2|200ms",
				"54 blocked|latch in transition|latch owner in transition (-4)||1|400ms",
				"53 blocked|deferred recovery|deferred recovery transaction (-3)||1|300ms",
				"52 blocked||51||0|0s",
			},
			blocked: 4,
		},
		"a blocker that ended between two reads": {
			sessionFixture: sessionFixture{
				requests: [][]driver.Value{waiter(51, 50, 100)},
				sessions: sessions(51),
			},
			want:    []string{"51 blocked|unknown session|50||1|100ms"},
			blocked: 1,
		},
		"sessions that wait for each other": {
			sessionFixture: sessionFixture{
				requests: [][]driver.Value{waiter(51, 52, 100), waiter(52, 51, 200), waiter(53, 52, 300)},
				sessions: sessions(51, 52, 53),
			},
			want: []string{
				"51 blocked and blocking|circle|52||3|300ms",
				"52 blocked and blocking||51||1|0s",
				"53 blocked||52||0|0s",
			},
			blocked: 3,
		},
		"the workers of a parallel query wait": {
			sessionFixture: sessionFixture{
				workers:        []fixtureWorker{{"a", 70, 0, "LCK_M_S", 4000}},
				otherLockWaits: maxLockWaitsToName - 1,
				waits:          [][]driver.Value{{[]byte("a"), 70, 50, "LCK_M_S", 4000, "RID: 1"}},
				requests:       [][]driver.Value{parallel},
				sessions:       sessions(50, 70),
			},
			want: []string{
				"50 root blocker|session|||1|4s",
				"70 blocked||50|50|0|0s",
			},
			blocked: 1,
		},
		"too many waits to name the blocker of a parallel query": {
			sessionFixture: sessionFixture{
				workers: []fixtureWorker{
					{"a", 70, 0, "LCK_M_X", 3000},
					{"b", 70, 0, "LCK_M_S", 4000},
				},
				otherLockWaits: maxLockWaitsToName - 1,
				requests:       [][]driver.Value{parallel, waiter(51, 50, 100)},
				sessions:       sessions(50, 51, 70),
			},
			want: []string{
				"50 root blocker|session|||1|100ms",
				"70 blocked|unknown session|unknown session||1|4s",
				"51 blocked||50|50|0|0s",
			},
			blocked: 2,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, connections := newCountedPool(t)
			expectSampledServer(mock, localAgo(time.Hour))
			test.expect(mock)
			if len(test.requests) > 0 {
				expectSessionDetails(mock)
			}

			sample, got, err := NewSessionSampler(db).Read(t.Context())
			require.NoError(t, err)
			var lines []string
			for _, s := range got {
				if s.ID == 70 {
					assert.Equal(t, "LCK_M_S", s.WaitType)
					assert.Equal(t, 4*time.Second, s.WaitTime)
				}
				var root string
				if s.Root != nil {
					root = fmt.Sprint(s.Root.Session)
					assert.Equal(t, "app"+root, s.Root.Application)
				}
				lines = append(
					lines,
					fmt.Sprintf(
						"%d %s|%s|%s|%s|%d|%s",
						s.ID,
						s.Role,
						s.Head,
						s.BlockedBy,
						root,
						s.BlockedSessions,
						s.LongestWait,
					),
				)
			}
			assert.Equal(t, test.want, lines)
			assert.Equal(t, len(test.want), sample.Sessions)
			assert.Equal(t, test.blocked, sample.BlockedSessions)
			assert.Equal(t, sessionhistory.Server{
				Name:  `HOST\SQL`,
				Start: "2026-12-22T11:00:00.000",
			}, sample.Server)
			assert.True(t, serverNow.Equal(sample.ServerTime))
			assert.Equal(t, sessionhistory.Threshold{
				Duration: 20 * time.Second,
				Known:    true,
			}, sample.Threshold)
			assert.Equal(t, 1, *connections, "another connection can reach another server")
		})
	}
}

// A connection pool logs in again when it hands out a connection, and a .NET TransactionScope keeps its transaction then.
func TestSessionSampler_SameBlocker(t *testing.T) {
	type use struct {
		login       time.Time // local, without a time zone
		transaction int64
		restarted   bool // SQL Server, since the last sample
		blocks      bool
	}
	login := localAgo(time.Hour)
	db, mock := newMockDB(t)
	sampler := NewSessionSampler(db)
	started := localAgo(2 * time.Hour)
	var got []string
	for _, u := range []use{
		{login: login, transaction: 7, blocks: true},
		{login: login.Add(time.Minute), transaction: 7},
		{login: login.Add(2 * time.Minute), transaction: 7, blocks: true},
		{login: login.Add(2 * time.Minute), transaction: 8, blocks: true},
		{login: login.Add(2 * time.Minute), transaction: 9, blocks: true},
		{login: login.Add(3 * time.Minute), transaction: 9, restarted: true, blocks: true},
	} {
		if u.restarted {
			started = started.Add(time.Hour)
		}
		expectSampledServer(mock, started)
		waiter := fixtureRequest{
			id:      51,
			status:  "suspended",
			command: "UPDATE",
		}
		if u.blocks {
			waiter.blockedBy, waiter.waitType, waiter.waitMs = 50, "LCK_M_X", 1000
		}
		blocker := fixtureSession(50, true, "app50", 1)
		blocker[13] = u.login
		sessionFixture{
			requests:     [][]driver.Value{waiter.values()},
			transactions: [][]driver.Value{{50, serverNow.Add(-time.Hour), u.transaction}},
			sessions:     [][]driver.Value{blocker, fixtureSession(51, true, "app51", 1)},
		}.expect(mock)
		expectSessionDetails(mock)

		_, sessions, err := sampler.Read(t.Context())
		require.NoError(t, err)
		if !u.blocks {
			continue
		}
		require.Len(t, sessions, 2)
		require.Equal(t, 50, sessions[0].ID)
		assert.Equal(t, sessions[0].BlockerID(), sessions[1].RootBlocker)
		got = append(got, fmt.Sprintf("%d after %v", u.transaction, sessions[0].LoginTime.Sub(login.UTC())))
	}
	assert.Equal(t, []string{"7 after 0s", "7 after 0s", "8 after 2m0s", "9 after 2m0s", "9 after 3m0s"}, got)
}

func TestSessionSampler_WorkerActivity(t *testing.T) {
	parallel := fixtureRequest{
		id:       70,
		status:   "suspended",
		command:  "SELECT",
		waitType: "CXCONSUMER",
		waitMs:   100,
	}.values()
	workers := func(waitType string, count int) []fixtureWorker {
		out := make([]fixtureWorker, count)
		for i := range out {
			out[i] = fixtureWorker{fmt.Sprint(waitType, i), 70, 0, waitType, 1000}
		}
		return out
	}
	tests := map[string]struct {
		workers []fixtureWorker
		waits   [][]driver.Value
		want    string
	}{
		"no workers": {},
		"the workers read from disk": {
			workers: slices.Concat(workers("CXPACKET", 5), workers("PAGEIOLATCH_SH", 3)),
			want:    "PAGEIOLATCH_SH",
		},
		"the workers use the CPU": {
			workers: slices.Concat(workers("CXPACKET", 4), workers("", 4)),
			want:    "CPU",
		},
		"one of the workers uses the CPU": {
			workers: slices.Concat(workers("PAGEIOLATCH_SH", 7), workers("", 1)),
			want:    "CPU",
		},
		"a worker waits for a lock": {
			workers: slices.Concat(workers("PAGEIOLATCH_SH", 7), workers("LCK_M_S", 1)),
			waits:   [][]driver.Value{},
			want:    "LCK_M_S",
		},
		"several waits of one kind": {
			workers: slices.Concat(
				workers("IO_COMPLETION", 1),
				workers("ASYNC_IO_COMPLETION", 3),
				workers("BACKUPIO", 2),
			),
			want: "ASYNC_IO_COMPLETION",
		},
		"the workers wait for each other": {
			workers: slices.Concat(workers("CXPACKET", 8)),
			want:    "CXPACKET",
		},
		"workers of another request of the session": {
			workers: []fixtureWorker{{"a", 70, 1, "PAGEIOLATCH_SH", 8}},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			expectSampledServer(mock, localAgo(time.Hour))
			sessionFixture{
				requests: [][]driver.Value{parallel},
				workers:  test.workers,
				waits:    test.waits,
				sessions: [][]driver.Value{fixtureSession(70, true, "report", 0)},
			}.expect(mock)
			expectSessionDetails(mock)

			_, got, err := NewSessionSampler(db).Read(t.Context())
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, test.want, got[0].WorkerActivity)
			assert.Equal(t, "CXCONSUMER", got[0].WaitType, "the wait of the main thread")
			assert.Equal(t, "Parallelism", got[0].WaitCategory)
		})
	}
}

// The limit must not change what the history says about a blocker.
func TestSessionSampler_ReadLimit(t *testing.T) {
	db, mock := newMockDB(t)

	const waiters = 2 * maxSampleSessions
	requests, sessions := [][]driver.Value{}, [][]driver.Value{fixtureSession(1000, true, "blocker", 1)}
	for id := range waiters {
		requests = append(requests, fixtureRequest{
			id:        id + 1,
			status:    "suspended",
			command:   "UPDATE",
			blockedBy: 1000,
			waitType:  "LCK_M_X",
			waitMs:    id,
		}.values())
		sessions = append(sessions, fixtureSession(id+1, true, "waiter", 0))
	}
	expectSampledServer(mock, localAgo(time.Hour))
	sessionFixture{
		requests: requests,
		sessions: sessions,
	}.expect(mock)
	expectSessionDetails(mock)

	sample, got, err := NewSessionSampler(db).Read(t.Context())
	require.NoError(t, err)
	assert.Equal(t, waiters+1, sample.Sessions)
	assert.Equal(t, waiters, sample.BlockedSessions)
	assert.Equal(t, 1, sample.Heads)
	require.Len(t, got, maxSampleSessions)
	assert.Equal(t, 1000, got[0].ID)
	assert.Equal(t, waiters, got[0].BlockedSessions)
	assert.Equal(t, waiters, got[1].ID, "the longest wait goes first")
}

func TestReadFailure(t *testing.T) {
	tests := map[string]struct {
		err    error
		number int
	}{
		"timeout": {err: context.DeadlineExceeded},
		"permission": {err: mssqlDriver.Error{
			Number:  300,
			Message: "VIEW SERVER STATE permission was denied",
		}, number: 300},
		"login": {err: mssqlDriver.Error{
			Number:  18456,
			Message: "Login failed for user 'x'",
		}, number: 18456},
		"server": {err: mssqlDriver.Error{
			Number:  8134,
			Message: "secret text",
		}, number: 8134},
		"network": {err: errors.New("dial tcp 192.0.2.1:1433")},
	}
	reasons := make(map[string]string)
	for name, test := range tests {
		reason, number := ReadFailure(fmt.Errorf("reading requests: %w", test.err))
		assert.Equal(t, test.number, number, name)
		assert.NotContains(t, reason, test.err.Error(), name)
		assert.Empty(t, reasons[reason], "%s and %s", name, reasons[reason])
		reasons[reason] = name
	}
}

func expectSampledServer(mock sqlmock.Sqlmock, started time.Time) {
	mock.ExpectQuery("SYSUTCDATETIME").WillReturnRows(rowsOf(6, [][]driver.Value{
		{serverNow.UTC(), `HOST\SQL`, started, "16.0.1.1", 3, 20},
	}))
}

// newCountedPool is newMockDB with a pool that connects again for every use, and the number of its connections.
func newCountedPool(t *testing.T) (*sql.DB, sqlmock.Sqlmock, *int) {
	t.Helper()
	dsn := rand.Text()
	first, mock, err := sqlmock.NewWithDSN(dsn)
	require.NoError(t, err)
	connector := &countingConnector{
		driver: first.Driver(),
		dsn:    dsn,
	}
	db := sql.OpenDB(connector)
	db.SetMaxIdleConns(0)
	t.Cleanup(func() {
		assert.NoError(t, mock.ExpectationsWereMet())
		_ = db.Close()
		_ = first.Close()
	})
	return db, mock, &connector.connections
}

type countingConnector struct {
	driver      driver.Driver
	dsn         string
	connections int
}

func (c *countingConnector) Driver() driver.Driver { return c.driver }

func (c *countingConnector) Connect(context.Context) (driver.Conn, error) {
	c.connections++
	return c.driver.Open(c.dsn)
}

func expectSessionDetails(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("sys.databases").WillReturnRows(rowsOf(2, nil))
	mock.ExpectQuery("dm_exec_connections").WillReturnRows(rowsOf(4, nil), rowsOf(5, nil))
}

// Compare the cost of building samples before the row limit in a blocking
// storm. Timing is a local trend, not a CI assertion.
func BenchmarkSampledSessions(b *testing.B) {
	for _, roots := range []int{1, 250} {
		b.Run(fmt.Sprintf("%d-roots", roots), func(b *testing.B) {
			var rows []*sessionRow
			for i := range roots {
				rows = append(rows, idleRow(51+i))
			}
			for i := range 500 {
				row := blockedRow(1000+i, 0, 51+i%roots)
				row.wait = sessionWait{waitType: "LCK_M_X", time: time.Duration(i) * time.Second}
				rows = append(rows, row)
			}
			tree, err := linkBlockingTree(b.Context(), rows)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				newSampledSessions(rows, tree)
			}
		})
	}
}
