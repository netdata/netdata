// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"database/sql"
	"database/sql/driver"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverNow is the time of the fixture server, two hours ahead of UTC.
var serverNow = time.Date(2026, 12, 22, 12, 0, 0, 0, time.FixedZone("", 2*60*60))

// localAgo is a datetime of the server: its local time without a time zone, which the driver reads as UTC.
func localAgo(d time.Duration) time.Time {
	t := serverNow.Add(-d)
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), t.Second(), t.Nanosecond(), time.UTC)
}

// sessionFixture is what a server answers. The driver values are in the order of the statements.
type sessionFixture struct {
	requests [][]driver.Value
	// workers of parallel queries. Without any, the server is not asked for more about them.
	workers        []fixtureWorker
	otherLockWaits int              // tasks that are no workers of a parallel query
	waits          [][]driver.Value // of tasks: address, session, blocker, wait type, milliseconds, resource; nil when not asked for
	grants         [][]driver.Value // of memory: session, request, pool, queue, KB, time; nil when not asked for
	// later has the requests that run after these reads. Without it, they are the same.
	later         [][]driver.Value
	notAskedLater bool             // when the reads found nothing about a request
	transactions  [][]driver.Value // session, start, ID
	sessions      [][]driver.Value
}

// fixtureWorker is a worker of a parallel query.
type fixtureWorker struct {
	task             string
	session, request int
	waitType         string // empty when it runs
	waitMs           int
}

type fixtureRequest struct {
	id, request  int
	status       string
	command      string
	handle       []byte
	start, end   int
	blockedBy    any
	waitType     any
	waitMs       int
	resource     string
	transactions int
	cpuMs        int
	logicalReads int
	writes       int
	started      time.Duration // before serverNow
	isolation    int
	queryHash    any
	databaseID   int
	connection   []byte
	task         []byte
}

func (r fixtureRequest) values() []driver.Value {
	return []driver.Value{
		serverNow.Add(-r.started), r.id, r.request, localAgo(r.started), r.status, r.command, r.handle,
		r.start, r.end, r.databaseID, r.blockedBy, r.waitType, r.waitMs, r.resource,
		r.transactions, r.cpuMs, r.logicalReads, r.writes, r.isolation, r.queryHash,
		max(0, r.started.Milliseconds()), r.connection, r.task,
	}
}

func fixtureSession(id int, user bool, app string, transactions int) []driver.Value {
	return fixtureSessionStatus(id, user, "sleeping", app, transactions)
}

func fixtureLastStart(status string) time.Time {
	if status == "running" {
		return localAgo(2 * time.Millisecond)
	}
	return localAgo(2 * time.Minute)
}

func fixtureLastActivity(status string) time.Time {
	if status == "running" {
		return serverNow.Add(-2 * time.Millisecond)
	}
	return serverNow.Add(-time.Minute)
}

func fixtureSessionStatus(id int, user bool, status, app string, transactions int) []driver.Value {
	return []driver.Value{
		id, user, status, "login of " + app, "host of " + app, app,
		localAgo(time.Hour), fixtureLastStart(status), localAgo(time.Minute), 7,
		transactions, 2, serverNow, serverNow.Add(-time.Hour), fixtureLastActivity(status),
	}
}

func rowsOf(columns int, values [][]driver.Value) *sqlmock.Rows {
	rows := sqlmock.NewRows(strings.Split(strings.Repeat("c,", columns-1)+"c", ","))
	for _, v := range values {
		rows.AddRow(v...)
	}
	return rows
}

func (f sessionFixture) expect(mock sqlmock.Sqlmock) {
	f.expectRequests(mock)
	mock.ExpectQuery("dm_tran_session_transactions").WillReturnRows(transactionResults(f.transactions)...)
	mock.ExpectQuery("dm_exec_sessions").WillReturnRows(rowsOf(15, f.sessions))
}

// expectRequests expects the reads up to the one of the transactions. All sessions logged in an hour ago.
func (f sessionFixture) expectRequests(mock sqlmock.Sqlmock) {
	var logins, tasks, workers, keys [][]driver.Value
	for _, session := range f.sessions {
		logins = append(logins, []driver.Value{session[0], localAgo(time.Hour)})
	}
	for _, w := range f.workers {
		tasks = append(tasks, []driver.Value{[]byte("worker " + w.task), []byte(w.task), w.session, w.request})
		workers = append(workers, []driver.Value{[]byte("worker " + w.task), []byte(w.task), w.waitMs, w.waitType})
	}
	for range f.otherLockWaits {
		workers = append(workers, []driver.Value{[]byte("worker"), []byte("main thread"), 1000, "LCK_M_X"})
	}
	results := []*sqlmock.Rows{rowsOf(2, logins), rowsOf(23, f.requests), rowsOf(4, tasks)}
	if tasks != nil {
		results = append(results, rowsOf(4, workers))
	}
	mock.ExpectQuery("dm_os_tasks").WillReturnRows(results...)
	if f.waits != nil {
		mock.ExpectQuery("dm_os_waiting_tasks").WillReturnRows(rowsOf(6, f.waits))
	}
	if f.grants != nil {
		mock.ExpectQuery("dm_exec_query_memory_grants").WillReturnRows(rowsOf(6, f.grants))
	}
	if (f.workers != nil || len(f.waits) > 0 || f.grants != nil) && !f.notAskedLater {
		later := f.later
		if later == nil {
			later = f.requests
		}
		for _, r := range later {
			keys = append(keys, []driver.Value{r[1], r[2], r[3], r[21], r[22]})
		}
		mock.ExpectQuery("dm_exec_requests").WillReturnRows(rowsOf(5, keys))
	}
}

func transactionResults(transactions [][]driver.Value) []*sqlmock.Rows {
	var sessions, active [][]driver.Value
	for _, t := range transactions {
		sessions = append(sessions, []driver.Value{t[2], t[0]})
		active = append(active, []driver.Value{t[2], t[1]})
	}
	if sessions == nil {
		return []*sqlmock.Rows{rowsOf(2, nil)}
	}
	return []*sqlmock.Rows{rowsOf(2, sessions), rowsOf(2, active)}
}

func TestSessionReader_ReadSessions(t *testing.T) {
	db, mock := newMockDB(t)

	lockWait := func(d time.Duration, resource string) sessionWait {
		return sessionWait{
			waitType: "LCK_M_X",
			time:     d,
			resource: resource,
		}
	}
	sessionFixture{
		workers: []fixtureWorker{
			{"a", 57, 0, "LCK_M_X", 4000},
			{"b", 57, 0, "LCK_M_X", 5000},
			{"c", 57, 0, "LCK_M_X", 3000},
		},
		waits: [][]driver.Value{
			{[]byte("a"), 57, 60, "LCK_M_X", 4000, "keylock a"},
			{[]byte("b"), 57, 12, "LCK_M_X", 5000, "keylock b"},
			{[]byte("c"), 57, 12, "LCK_M_X", 3000, "keylock c"},
			{[]byte("main thread"), 12, 60, "LCK_M_X", 6000, "KEY: x"},
		},
		requests: [][]driver.Value{
			fixtureRequest{
				id:       5,
				status:   "background",
				command:  "CHECKPOINT",
				waitType: "CHECKPOINT_QUEUE",
				waitMs:   10,
			}.values(),
			fixtureRequest{
				id:        12,
				status:    "suspended",
				command:   "BRKR TASK",
				blockedBy: 60,
				waitType:  "LCK_M_X",
				waitMs:    6000,
				resource:  "KEY: x",
			}.values(),
			fixtureRequest{
				id:        13,
				status:    "suspended",
				command:   "TASK MANAGER",
				blockedBy: 63,
				waitType:  "LCK_M_X",
				waitMs:    7000,
				resource:  "KEY: y",
			}.values(),
			fixtureRequest{
				id:        14,
				status:    "suspended",
				command:   "GHOST CLEANUP",
				blockedBy: -2,
				waitType:  "LCK_M_X",
				waitMs:    8000,
				resource:  "KEY: z",
			}.values(),
			fixtureRequest{
				id:        56,
				status:    "suspended",
				command:   "SELECT",
				blockedBy: -5,
				waitType:  "PAGEIOLATCH_SH",
				waitMs:    12,
				resource:  "7:1:100",
			}.values(),
			fixtureRequest{
				id:           57,
				status:       "suspended",
				command:      "SELECT",
				handle:       []byte{2, 0xab},
				start:        10,
				end:          30,
				blockedBy:    0,
				waitType:     "CXCONSUMER",
				waitMs:       5001,
				transactions: 1,
				cpuMs:        1500,
				logicalReads: 20,
				writes:       3,
				started:      8 * time.Second,
				isolation:    2,
				queryHash:    "0x0102",
				databaseID:   7,
			}.values(),
			fixtureRequest{
				id:        58,
				status:    "running",
				command:   "SELECT",
				blockedBy: 58,
				started:   -time.Millisecond,
			}.values(),
			fixtureRequest{
				id:      59,
				status:  "running",
				command: "SELECT",
			}.values(),
		},
		transactions: [][]driver.Value{
			{57, serverNow.Add(-9 * time.Second), 1000 + 57},
			{61, serverNow.Add(-30 * time.Minute), 1000 + 61},
			{61, serverNow.Add(-29 * time.Minute), 2000 + 61},
			{62, serverNow.Add(-time.Second), 1000 + 62},
			{64, serverNow.Add(-time.Millisecond), 1000 + 64},
			{7, serverNow.Add(-time.Second), 1000 + 7},
		},
		sessions: [][]driver.Value{
			fixtureSession(5, false, "system", 0),
			fixtureSession(7, false, "idle system", 1),
			fixtureSession(12, false, "broker", 0),
			fixtureSession(13, false, "only waits", 0),
			fixtureSession(14, false, "waits for an orphaned transaction", 0),
			fixtureSession(56, true, "reads a page", 0),
			fixtureSession(57, true, "report", 1),
			fixtureSession(58, true, "self", 0),
			// 59 ended after its request was read.
			fixtureSession(60, true, "applock", 0),
			fixtureSession(61, true, "forgotten", 1),
			fixtureSession(62, true, "committed meanwhile", 0),
			// The requests of 63 and 64 started after the requests were read.
			fixtureSessionStatus(63, true, "running", "blocker that works again", 1),
			fixtureSessionStatus(64, true, "running", "started meanwhile", 1),
		},
	}.expect(mock)

	rows, err := sessionReader{
		db: db,
	}.readSessions(t.Context(), true)
	require.NoError(t, err)

	session := func(app string, user bool, status string, tx int) *sessionInfo {
		return &sessionInfo{
			userProcess:      user,
			status:           status,
			login:            "login of " + app,
			host:             "host of " + app,
			application:      app,
			loginLocal:       localAgo(time.Hour),
			lastRequestStart: sql.NullTime{Time: fixtureLastStart(status), Valid: true},
			lastRequestEnd:   sql.NullTime{Time: localAgo(time.Minute), Valid: true},
			now:              serverNow,
			loginTime:        serverNow.Add(-time.Hour),
			lastActivity:     sql.NullTime{Time: fixtureLastActivity(status), Valid: true},
			databaseID:       7,
			openTransactions: tx,
			isolationLevel:   2,
		}
	}
	want := []*sessionRow{
		{
			sessionID:    12,
			status:       "suspended",
			command:      "BRKR TASK",
			requestStart: serverNow,
			hasDuration:  true,
			wait:         lockWait(6*time.Second, "KEY: x"),
			blockers:     []sessionBlocker{{60, lockWait(6*time.Second, "KEY: x")}},
			session:      session("broker", false, "sleeping", 0),
		},
		{
			sessionID:    13,
			status:       "suspended",
			command:      "TASK MANAGER",
			requestStart: serverNow,
			hasDuration:  true,
			wait:         lockWait(7*time.Second, "KEY: y"),
			blockers:     []sessionBlocker{{63, lockWait(7*time.Second, "KEY: y")}},
			session:      session("only waits", false, "sleeping", 0),
		},
		{
			sessionID:    14,
			status:       "suspended",
			command:      "GHOST CLEANUP",
			requestStart: serverNow,
			hasDuration:  true,
			wait:         lockWait(8*time.Second, "KEY: z"),
			blockers:     []sessionBlocker{{-2, lockWait(8*time.Second, "KEY: z")}},
			session:      session("waits for an orphaned transaction", false, "sleeping", 0),
		},
		{
			sessionID:    56,
			status:       "suspended",
			command:      "SELECT",
			requestStart: serverNow,
			hasDuration:  true,
			wait: sessionWait{
				waitType: "PAGEIOLATCH_SH",
				time:     12 * time.Millisecond,
				resource: "7:1:100",
			},
			blockers: []sessionBlocker{},
			session:  session("reads a page", true, "sleeping", 0),
		},
		{
			sessionID:    57,
			status:       "suspended",
			command:      "SELECT",
			requestStart: serverNow.Add(-8 * time.Second),
			duration:     8 * time.Second,
			hasDuration:  true,
			wait:         lockWait(5*time.Second, "keylock b"),
			blockers: []sessionBlocker{
				{12, lockWait(5*time.Second, "keylock b")},
				{60, lockWait(4*time.Second, "keylock a")},
			},
			cpuTime:          1500 * time.Millisecond,
			logicalReads:     20,
			writes:           3,
			isolationLevel:   2,
			queryHash:        "0x0102",
			workers:          "LCK_M_X",
			session:          session("report", true, "sleeping", 1),
			databaseID:       7,
			openTransactions: 1,
			transactionStart: serverNow.Add(-9 * time.Second),
			transactionID:    1057,
			textKey: sessionTextKey{
				handle: "02ab",
				start:  6,
				length: 11,
			},
		},
		{
			sessionID:    58,
			status:       "running",
			command:      "SELECT",
			requestStart: serverNow.Add(time.Millisecond),
			hasDuration:  true,
			blockers:     []sessionBlocker{},
			session:      session("self", true, "sleeping", 0),
		},
		{
			sessionID:      60,
			sessionOnly:    true,
			status:         "sleeping",
			duration:       time.Minute,
			hasDuration:    true,
			isolationLevel: 2,
			session:        session("applock", true, "sleeping", 0),
			databaseID:     7,
		},
		{
			sessionID:        61,
			sessionOnly:      true,
			status:           "sleeping",
			duration:         time.Minute,
			hasDuration:      true,
			isolationLevel:   2,
			session:          session("forgotten", true, "sleeping", 1),
			databaseID:       7,
			openTransactions: 1,
			transactionStart: serverNow.Add(-30 * time.Minute),
			transactionID:    1061,
		},
		{
			sessionID:        63,
			sessionOnly:      true,
			status:           "running",
			requestStart:     serverNow.Add(-2 * time.Millisecond),
			duration:         2 * time.Millisecond,
			hasDuration:      true,
			isolationLevel:   2,
			session:          session("blocker that works again", true, "running", 1),
			databaseID:       7,
			openTransactions: 1,
		},
	}
	assert.Equal(t, want, rows)
}

func TestOrderBlockers(t *testing.T) {
	wait := func(name string, d time.Duration) sessionWait {
		return sessionWait{
			waitType: name,
			time:     d,
		}
	}
	own := wait("OWN", time.Second)
	tests := map[string]struct {
		reported int
		waits    []sessionBlocker
		want     []sessionBlocker
	}{
		"not blocked": {
			want: []sessionBlocker{},
		},
		"the reported blocker comes before a longer wait": {
			reported: 60,
			waits:    []sessionBlocker{{61, wait("A", 9*time.Second)}, {60, wait("B", time.Second)}},
			want:     []sessionBlocker{{60, own}, {61, wait("A", 9*time.Second)}},
		},
		"the others keep their order when none is reported": {
			waits: []sessionBlocker{
				{62, wait("A", time.Second)},
				{61, wait("B", 3*time.Second)},
				{62, wait("C", 2*time.Second)},
			},
			want: []sessionBlocker{{62, wait("A", time.Second)}, {61, wait("B", 3*time.Second)}},
		},
		"a session that can be named comes before one that cannot": {
			reported: -4,
			waits:    []sessionBlocker{{-3, wait("A", 9*time.Second)}, {61, wait("B", time.Second)}},
			want:     []sessionBlocker{{61, wait("B", time.Second)}, {-4, own}, {-3, wait("A", 9*time.Second)}},
		},
		"a latch without a tracked owner has no blocker": {
			reported: -5,
			waits:    []sessionBlocker{{-5, wait("A", 9*time.Second)}, {61, wait("B", time.Second)}},
			want:     []sessionBlocker{{61, wait("B", time.Second)}},
		},
		"its own session does not block it": {
			reported: 57,
			waits:    []sessionBlocker{{57, wait("A", time.Second)}},
			want:     []sessionBlocker{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := orderBlockers(57, sessionBlocker{test.reported, own}, test.waits, nil)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestNewSessionTextKey(t *testing.T) {
	const whole = maxQueryTextLength + 1
	tests := map[string]struct {
		handle     []byte
		start, end int
		want       sessionTextKey
	}{
		"no handle":              {},
		"handle of zeros":        {handle: make([]byte, 20)},
		"whole text":             {handle: []byte{1}, end: -1, want: sessionTextKey{"01", 1, whole}},
		"no offsets":             {handle: []byte{1}, want: sessionTextKey{"01", 1, whole}},
		"offsets not known":      {handle: []byte{1}, start: -1, end: -1, want: sessionTextKey{"01", 1, whole}},
		"first statement":        {handle: []byte{1}, end: 18, want: sessionTextKey{"01", 1, 10}},
		"statement in between":   {handle: []byte{1}, start: 20, end: 38, want: sessionTextKey{"01", 11, 10}},
		"last statement":         {handle: []byte{1}, start: 20, end: -1, want: sessionTextKey{"01", 11, whole}},
		"statement that is long": {handle: []byte{1}, start: 20, end: 1_000_000, want: sessionTextKey{"01", 11, whole}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, newSessionTextKey(test.handle, test.start, test.end))
		})
	}
}

func TestSessionReader_ReadTexts(t *testing.T) {
	db, mock := newMockDB(t)

	// One text more than a batch takes, a text that two rows share, and a row without text.
	var rows []*sessionRow
	for i := range sessionTextBatch + 1 {
		rows = append(rows, &sessionRow{
			textKey: newSessionTextKey([]byte{byte(i + 1)}, 0, 0),
		})
	}
	shared := &sessionRow{
		textKey: rows[1].textKey,
	}
	none := &sessionRow{}
	rows = append(rows, shared, none)

	first := make([]driver.Value, 0, 3*sessionTextBatch)
	second := []driver.Value{"33", 1, maxQueryTextLength + 1}
	for i := range sessionTextBatch {
		first = append(first, rows[i].textKey.handle, 1, maxQueryTextLength+1)
		if i > 0 {
			second = append(second, "", 0, 0)
		}
	}
	mock.ExpectQuery("dm_exec_sql_text").WithArgs(first...).WillReturnRows(rowsOf(3, [][]driver.Value{
		{0, true, nil},
		{1, false, "  SELECT 1;\n"},
		{2, false, "\n" + strings.Repeat("x", maxQueryTextLength)},
		{3, false, strings.Repeat("界", 1500)},
		{5, false, "(@a int /* first */, @b int)\r\nSELECT @a"},
	}))
	mock.ExpectQuery("dm_exec_sql_text").WithArgs(second...).WillReturnRows(rowsOf(3, [][]driver.Value{
		{0, false, "SELECT 2"},
	}))

	require.NoError(t, sessionReader{
		db: db,
	}.readTexts(t.Context(), rows))

	assert.Equal(t, map[string]sessionText{
		"encrypted": {
			encrypted: true,
		},
		"plain": {
			sql: "SELECT 1;",
		},
		"same text": {
			sql: "SELECT 1;",
		},
		"too long": {
			sql: strings.Repeat("x", maxQueryTextLength-4) + "...",
		},
		"multibyte": {
			sql: strings.Repeat("界", (maxQueryTextLength-3)/3) + "...",
		},
		"dropped by the server": {},
		"parameters": {
			sql: "SELECT @a",
		},
		"second batch": {
			sql: "SELECT 2",
		},
		"no handle": {},
	}, map[string]sessionText{
		"encrypted":             rows[0].text,
		"plain":                 rows[1].text,
		"same text":             shared.text,
		"too long":              rows[2].text,
		"multibyte":             rows[3].text,
		"dropped by the server": rows[4].text,
		"parameters":            rows[5].text,
		"second batch":          rows[sessionTextBatch].text,
		"no handle":             none.text,
	})
}

// A locked text fails the statement for all the texts in it. The others must still be read.
func TestSessionReader_ReadTexts_LockedModule(t *testing.T) {
	db, mock := newMockDB(t)

	row := func(handle byte, start int) *sessionRow {
		return &sessionRow{
			textKey: newSessionTextKey([]byte{handle}, start, -1),
		}
	}
	first, locked, sameModule, last := row(1, 0), row(2, 0), row(2, 40), row(3, 0)

	lockTimeout := mssqlDriver.Error{
		Number:  1222,
		Message: "Lock request time out period exceeded.",
	}
	text := func(sql string) *sqlmock.Rows {
		return rowsOf(3, [][]driver.Value{{0, false, sql}})
	}
	mock.ExpectQuery("dm_exec_sql_text").WillReturnError(lockTimeout)
	mock.ExpectQuery("dm_exec_sql_text").WillReturnRows(text("SELECT 1"))
	mock.ExpectQuery("dm_exec_sql_text").WillReturnError(lockTimeout)
	mock.ExpectQuery("dm_exec_sql_text").WillReturnRows(text("SELECT 3"))

	require.NoError(t, sessionReader{
		db: db,
	}.readTexts(t.Context(), []*sessionRow{first, locked, sameModule, last}))
	assert.Equal(t, map[string]sessionText{
		"first": {
			sql: "SELECT 1",
		},
		"locked": {
			locked: true,
		},
		"another statement of the locked module": {
			locked: true,
		},
		"last": {
			sql: "SELECT 3",
		},
	}, map[string]sessionText{
		"first":                                  first.text,
		"locked":                                 locked.text,
		"another statement of the locked module": sameModule.text,
		"last":                                   last.text,
	})
}

func TestSessionReader_RequestDurationAcrossClockChange(t *testing.T) {
	for name, shift := range map[string]time.Duration{"spring": time.Hour, "autumn": -time.Hour} {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			const duration = 10 * time.Minute
			req := fixtureRequest{id: 57, started: duration}.values()
			req[3] = localAgo(duration + shift)
			sessionFixture{
				requests: [][]driver.Value{req},
			}.expectRequests(mock)
			read, err := (sessionReader{
				db: db,
			}).readRequests(t.Context())
			require.NoError(t, err)
			require.Len(t, read.requests, 1)
			assert.Equal(t, duration, read.requests[0].duration)
		})
	}
}

// Both the coordinator and a parallel worker saw a blocker before its ID was reused.
// The replacement also has a transaction, but the sampled start belongs to the old login.
func TestSessionReader_ReassignedBlocker(t *testing.T) {
	db, mock := newMockDB(t)
	replacement := fixtureSession(60, true, "replacement", 1)
	replacement[6] = localAgo(time.Second)
	sessionFixture{
		workers: []fixtureWorker{{"a", 57, 0, "LCK_M_X", 4000}},
		waits:   [][]driver.Value{{[]byte("a"), 57, 60, "LCK_M_X", 4000, "keylock"}},
		requests: [][]driver.Value{
			fixtureRequest{id: 57, blockedBy: 60, started: 8 * time.Second}.values(),
		},
		transactions: [][]driver.Value{{60, serverNow.Add(-time.Minute), 1000 + 60}},
		sessions: [][]driver.Value{
			fixtureSessionStatus(57, true, "running", "worker", 0), replacement,
		},
	}.expect(mock)

	rows, err := (sessionReader{
		db: db,
	}).readSessions(t.Context(), true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 57, rows[0].sessionID)
	assert.Empty(t, rows[0].blockers)
}

func TestSessionReader_ReadConnections(t *testing.T) {
	info := func() *sessionInfo {
		return &sessionInfo{
			loginLocal: localAgo(time.Hour),
			lastRequestStart: sql.NullTime{
				Time:  localAgo(time.Minute),
				Valid: true,
			},
			lastRequestEnd: sql.NullTime{
				Time:  localAgo(time.Second),
				Valid: true,
			},
		}
	}
	session := func(status string, login, start time.Duration) []driver.Value {
		return []driver.Value{60, status, localAgo(login), localAgo(start), localAgo(time.Second)}
	}
	connections := [][]driver.Value{
		{60, "192.0.2.1", localAgo(time.Hour), []byte{1}},
		{60, "192.0.2.2", localAgo(time.Second), nil}, // of another session with the same number of connections
		{60, "192.0.2.3", localAgo(time.Minute), []byte{3}},
		{60, "192.0.2.4", nil, []byte{4}},
	}
	tests := map[string]struct {
		session []driver.Value
		want    map[int]sessionConnection
	}{
		"slept all the time": {
			session: session("sleeping", time.Hour, time.Minute),
			want:    map[int]sessionConnection{60: {"192.0.2.2", newSessionTextKey([]byte{3}, 0, 0)}},
		},
		"runs another batch": {
			session: session("running", time.Hour, time.Minute),
			want:    map[int]sessionConnection{60: {clientAddress: "192.0.2.2"}},
		},
		"ran another batch": {
			session: session("sleeping", time.Hour, time.Millisecond),
			want:    map[int]sessionConnection{60: {clientAddress: "192.0.2.2"}},
		},
		"the number belongs to another login": {
			session: session("sleeping", time.Second, time.Minute),
			want:    map[int]sessionConnection{},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockDB(t)
			mock.ExpectQuery("dm_exec_connections").
				WillReturnRows(rowsOf(4, connections), rowsOf(5, [][]driver.Value{test.session}))
			got, err := (sessionReader{
				db: db,
			}).readConnections(t.Context(), map[int]*sessionInfo{60: info()})
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestSessionSet(t *testing.T) {
	want := []int{1, 7, 8, 51, math.MaxInt16}
	set := sessionSet(slices.Values(append([]int{unknownBlocker, -2, 0, math.MaxInt16 + 1}, want...))).Value.([]byte)
	var got []int
	for id := range len(set) * 8 {
		if set[id/8]&(1<<(id%8)) != 0 { // what selectedSessions does
			got = append(got, id)
		}
	}
	assert.Equal(t, want, got)
}
