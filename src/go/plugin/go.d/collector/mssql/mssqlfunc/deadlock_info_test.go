// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// deadlockServer is what SQL Server answers. Times are relative to the request.
type deadlockServer struct {
	missingPermission bool
	health, extra     eventSessionState
	ring              any // XML, a query error, or nil when nobody asks for it
}

// eventSessionState is an event session. The zero value is a server without it.
type eventSessionState struct {
	exists            bool
	noFile            bool
	noEvent           bool
	filtered          bool
	stopped           bool
	started           time.Duration
	dropped           int
	files             []time.Duration // when each was created, the oldest first
	deadlocks         []deadlockEvent // in the last file, or in the first one with firstDeleted
	firstDeleted      bool            // SQL Server deletes the first file after the read of the deadlocks
	err, filesErr     error
	oldestErr, rowErr error
}

type deadlockEvent struct {
	at     time.Duration
	text   string // empty for one outside of the timeframe
	digest []byte
}

func runningSession(age time.Duration, deadlocks ...deadlockEvent) eventSessionState {
	return eventSessionState{
		exists:    true,
		started:   -age,
		files:     []time.Duration{-age},
		deadlocks: deadlocks,
	}
}

var deadlockTestNow = time.Now().Truncate(time.Second)

func deadlockTime(at time.Duration) time.Time { return deadlockTestNow.Add(at) }

func eventText(t *testing.T, at time.Duration, graph string) string {
	t.Helper()
	text, err := os.ReadFile("internal/deadlock/testdata/" + graph + ".xml")
	require.NoError(t, err)
	return `<event name="xml_deadlock_report" package="sqlserver" timestamp="` +
		deadlockTime(at).UTC().Format(eventTimeLayout) + `"><data name="xml_report"><value>` + string(text) +
		`</value></data></event>`
}

func (s deadlockServer) expect(mock sqlmock.Sqlmock, useRingBuffer bool) {
	if s.missingPermission {
		defer expectMissingServerPermission(mock)
	}
	s.health.expectSession(mock, healthSessionName, deadlockEventName)
	if s.health.err != nil {
		return
	}
	s.extra.expectSession(mock, "netdata_deadlocks", deadlockEventName)
	if errors.Is(s.extra.err, context.Canceled) || errors.Is(s.extra.err, context.DeadlineExceeded) {
		return
	}
	if s.health.expectFiles(mock, healthSessionName, useRingBuffer) && s.ring != nil {
		query := mock.ExpectQuery("t.target_name = N'ring_buffer'")
		if err, ok := s.ring.(error); ok {
			query.WillReturnError(err)
		} else {
			rows := sqlmock.NewRows([]string{"target_data"})
			if s.ring != "" {
				rows.AddRow(s.ring)
			}
			query.WillReturnRows(rows)
		}
	}
	s.extra.expectFiles(mock, "netdata_deadlocks", false)
}

func deadlockFileName(name string, created time.Duration) string {
	return fmt.Sprintf("/log/%s_0_%d.xel", name, deadlockTime(created).UnixNano()/100+116_444_736_000_000_000)
}

func (s eventSessionState) expectSession(mock sqlmock.Sqlmock, name, event string) {
	query := mock.ExpectQuery("FROM sys.server_event_sessions AS ses").WithArgs(name, event)
	if s.err != nil {
		query.WillReturnError(s.err)
		return
	}
	rows := sqlmock.NewRows(make([]string, 9))
	if s.exists {
		file, started, target := any("/log/"+name+".xel"), any(nil), any(nil)
		if s.noFile {
			file = nil
		}
		if !s.stopped {
			started = deadlockTime(s.started)
			if len(s.files) > 0 {
				target = `<EventFileTarget><File name="` + deadlockFileName(name, s.files[len(s.files)-1]) + `"/></EventFileTarget>`
			}
		}
		rows.AddRow(deadlockTime(s.started), 5000, file, !s.noEvent, s.filtered, started, s.dropped, target, name)
	}
	query.WillReturnRows(rows)
}

// expectFiles reports whether the reader needs to try the ring buffer.
func (s eventSessionState) expectFiles(mock sqlmock.Sqlmock, name string, useRingBuffer bool) bool {
	if !s.exists || s.err != nil {
		return false
	}
	if s.noFile || useRingBuffer {
		return true
	}

	rows := sqlmock.NewRows([]string{"file_name", "at", "event_data", "digest"}).
		AddRow("/log/"+name+"_0_other_0_134000000000000000.xel", "2020-01-01T00:00:00.000Z", "another event session", nil)
	files := s.files
	if s.firstDeleted {
		files = s.files[1:]
	}
	var match any = sqlmock.AnyArg()
	for _, event := range s.deadlocks {
		if event.digest != nil {
			match = true
		}
		text := any(nil)
		if event.text != "" {
			text = event.text
		}
		file := s.files[len(s.files)-1]
		if s.firstDeleted {
			file = s.files[0]
		}
		rows.AddRow(deadlockFileName(name, file), deadlockTime(event.at).UTC().Format(eventTimeLayout), text, event.digest)
	}
	query := mock.ExpectQuery("WHERE f.object_name = N'xml_deadlock_report'").
		WithArgs("/log/"+name+"_0_*.xel", sqlmock.AnyArg(), sqlmock.AnyArg(), match)
	if s.filesErr != nil {
		query.WillReturnError(s.filesErr)
		return true
	}
	if s.rowErr != nil {
		rows.AddRow(nil, nil, nil, nil).RowError(len(s.deadlocks)+1, s.rowErr)
		query.WillReturnRows(rows)
		return true
	}
	query.WillReturnRows(rows)

	rows = sqlmock.NewRows([]string{"file_name"})
	if len(files) > 0 {
		rows.AddRow(deadlockFileName(name, files[0]))
	}
	oldest := mock.ExpectQuery("SELECT TOP \\(1\\) file_name").WithArgs("/log/"+name+"_0_*.xel", sqlmock.AnyArg())
	if s.oldestErr != nil {
		oldest.WillReturnError(s.oldestErr)
		return true
	}
	oldest.WillReturnRows(rows)
	return false
}

func deadlockRequest(view string, timeframe ...time.Duration) funcapi.RawMethodRequest {
	args := []string{}
	if view != "" {
		args = append(args, "view:"+view)
	}
	for i, name := range []string{"after", "before"}[:len(timeframe)] {
		args = append(args, fmt.Sprintf("%s:%d", name, deadlockTime(timeframe[i]).Unix()))
	}
	return funcapi.RawMethodRequest{
		Method: deadlockInfoMethodID,
		Args:   args,
	}
}

func (s deadlockServer) request(
	t *testing.T,
	req funcapi.RawMethodRequest,
	change func(*router),
) *funcapi.FunctionResponse {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion: 16,
	}
	if change != nil {
		change(router)
	}
	s.expect(mock, router.cfg.DeadlockInfo.UseRingBuffer)
	response := router.HandleRaw(t.Context(), req)
	assert.NoError(t, mock.ExpectationsWereMet())
	return response
}

// tableRows returns the visible values of each row by column name.
func tableRows(t *testing.T, response *funcapi.FunctionResponse, columns ...string) [][]any {
	t.Helper()
	require.Equal(t, 200, response.Status, response.Message)
	data := response.Data.([][]any)
	rows := make([][]any, len(data))
	for i := range data {
		for _, name := range columns {
			require.Contains(t, response.Columns, name)
			rows[i] = append(rows[i], data[i][response.Columns[name].(map[string]any)["index"].(int)])
		}
	}
	return rows
}

func TestDeadlockInfo_ListsDeadlocksWithTheirSessions(t *testing.T) {
	server := deadlockServer{
		health: runningSession(
			10*time.Hour,
			deadlockEvent{at: -3 * time.Hour},
			deadlockEvent{at: -40 * time.Minute, text: eventText(t, -40*time.Minute, "procedures")},
			deadlockEvent{at: -20 * time.Minute, text: eventText(t, -20*time.Minute, "three_sessions")},
		),
	}

	response := server.request(t, deadlockRequest("", -time.Hour), nil)

	at := func(minutes time.Duration) int64 { return deadlockTime(-minutes * time.Minute).UnixMilli() }
	assert.Equal(
		t,
		[][]any{
			{"3 sessions, 1 victim", at(20), nil, nil, nil, nil, nil, 1},
			{"Session 94", at(20), "Victim", "report-tool", "X key lock on shop.dbo.stock (pk_stock)", "S key lock on shop.dbo.orders (pk_orders)", "70", 1},
			{"Session 93", at(20), "Survivor", "billing-job", "X key lock on shop.dbo.customers (pk_customers)", "X key lock on shop.dbo.stock (pk_stock)", "94", 1},
			{"Session 70", at(20), "Survivor", "shop-web", "X key lock on shop.dbo.orders (pk_orders)", "X key lock on shop.dbo.customers (pk_customers)", "93", 1},
			{"2 sessions, 1 victim", at(40), nil, nil, nil, nil, nil, 1},
			{"Session 93", at(40), "Victim", "billing-job", "X key lock on shop.dbo.customers (pk_customers)", "X key lock on shop.dbo.orders (pk_orders)", "70", 1},
			{"Session 70", at(40), "Survivor", "shop-web", "X key lock on shop.dbo.orders (pk_orders)", "X key lock on shop.dbo.customers (pk_customers)", "93", 1},
		},
		tableRows(t, response, "Deadlock", "Time", "Role", "Application", "Held", "Waited For", "Blocked By", "Same Pattern"),
	)
}

func TestDeadlockInfo_LongTextWraps(t *testing.T) {
	columns := make(map[string]bool)
	for _, column := range deadlockColumns {
		columns[column.Name] = column.Wrap
	}
	for _, name := range []string{"Query", "Held", "Waited For", "Batch"} {
		assert.True(t, columns[name], name)
	}
}

func TestDeadlockInfo_SessionsBelongToTheirDeadlock(t *testing.T) {
	server := deadlockServer{
		health: runningSession(
			10*time.Hour,
			deadlockEvent{at: -20 * time.Minute, text: eventText(t, -20*time.Minute, "procedures")},
			deadlockEvent{at: -10 * time.Minute, text: eventText(t, -10*time.Minute, "parallel_query")},
		),
	}

	response := server.request(t, deadlockRequest("", -time.Hour), nil)

	require.NoError(t, funcapi.ValidateTreeParent(response.Columns))
	rows := tableRows(t, response, deadlockColRowID, deadlockColParent)
	require.Len(t, rows, 6)
	ids := make(map[any]bool)
	for i, row := range rows {
		assert.False(t, ids[row[0]], "duplicate row ID %v", row[0])
		ids[row[0]] = true
		if i%3 == 0 {
			assert.Nil(t, row[1])
		} else {
			assert.Equal(t, rows[i/3*3][0], row[1])
		}
	}
}

func TestDeadlockInfo_RecordedDatabase(t *testing.T) {
	const at = -20 * time.Minute
	base := eventText(t, at, "procedures")
	base = strings.ReplaceAll(base, "EXEC dbo.charge_customer", "EXEC &#x1;x") // invalid XML before repair
	for name, tc := range map[string]struct {
		attributes string
		want       any
	}{
		"recorded name": {`currentdb="5" currentdbname="archived"`, "archived"},
		"ID only":       {`currentdb="5"`, "Database ID 5"},
		"unknown":       {"", nil},
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.ReplaceAll(base, `currentdb="5" currentdbname="shop"`, tc.attributes)
			require.NotEqual(t, base, text)
			server := deadlockServer{health: runningSession(time.Hour, deadlockEvent{at: at, text: text})}
			list := server.request(t, deadlockRequest("deadlocks", -time.Hour), nil)
			assert.Equal(t, [][]any{{"2 sessions, 1 victim", nil}, {"Session 93", tc.want}, {"Session 70", tc.want}}, tableRows(t, list, "Deadlock", "Database"))
			patterns := server.request(t, deadlockRequest("patterns", -time.Hour), nil)
			assert.Equal(t, [][]any{{tc.want}}, tableRows(t, patterns, "Databases"))
		})
	}
}

func TestDeadlockInfo_TwoEventSessionsRecordTheSameDeadlock(t *testing.T) {
	const at = -20 * time.Minute
	server := deadlockServer{
		health: runningSession(10*time.Hour, deadlockEvent{at: at, text: eventText(t, at, "procedures")}),
		extra: runningSession(
			10*time.Hour,
			deadlockEvent{at: at + time.Millisecond, text: eventText(t, at+time.Millisecond, "procedures")},
			deadlockEvent{at: at + time.Minute, text: eventText(t, at+time.Minute, "three_sessions")},
		),
	}

	response := server.request(t, deadlockRequest("", -time.Hour), nil)

	rows := tableRows(t, response, "Deadlock", "Role")
	var deadlocks []any
	for _, row := range rows {
		if row[1] == nil {
			deadlocks = append(deadlocks, row[0])
		}
	}
	assert.Equal(t, []any{"3 sessions, 1 victim", "2 sessions, 1 victim"}, deadlocks)
}

func TestDeadlockInfo_CountsRepeatedDeadlocks(t *testing.T) {
	other := strings.NewReplacer(
		"7891", "7001",
		"balance - 1", "balance - 7",
		"<victimProcess id=\"process9967088c8\"/>", "<victimProcess id=\"process9932b8ca8\"/>",
	).Replace(eventText(t, -40*time.Minute, "procedures"))
	server := deadlockServer{
		health: runningSession(
			10*time.Hour,
			deadlockEvent{at: -50 * time.Minute, text: eventText(t, -50*time.Minute, "several_victims")},
			// The same graph at another time would be the same deadlock.
			deadlockEvent{at: -40 * time.Minute, text: other},
			deadlockEvent{at: -20 * time.Minute, text: eventText(t, -20*time.Minute, "procedures")},
		),
	}

	response := server.request(t, deadlockRequest("patterns", -time.Hour), nil)

	at := func(minutes time.Duration) int64 { return deadlockTime(-minutes * time.Minute).UnixMilli() }
	assert.Equal(
		t,
		[][]any{
			{2, 2, at(40), at(20), "shop.dbo.customers, shop.dbo.orders", "billing-job, shop-web", "billing-job, shop-web"},
			{1, 3, at(50), at(50), "shop.dbo.stock", "billing-job, report-tool, shop-web", "billing-job, report-tool"},
		},
		tableRows(t, response, "Deadlocks", "Victims", "First", "Last", "Objects", "Applications", "Victim Applications"),
	)
	assert.Equal(
		t,
		"1. shop.dbo.close_order, line 5: UPDATE dbo.customers SET balance = balance - ? WHERE id = @custome… "+
			"waited for X key lock on shop.dbo.customers (pk_customers)\n"+
			"2. shop.dbo.touch_order, line 1: UPDATE dbo.orders SET note = ? WHERE id = @orde… "+
			"waited for X key lock on shop.dbo.orders (pk_orders)",
		tableRows(t, response, "Queries")[0][0],
	)
}

func unidentifiedDeadlock(at time.Duration, prefix string) deadlockEvent {
	// The first waiting statement falls beyond the captured input buffer.
	return deadlockEvent{at: at, text: `<deadlock><victim-list><victimProcess id="a"/></victim-list><process-list>
<process id="a" spid="51"><executionStack><frame procname="adhoc" stmtstart="3000">unknown</frame></executionStack>
<inputbuf>` + prefix + `</inputbuf></process>
<process id="b" spid="52"><executionStack><frame procname="adhoc">UPDATE t SET v=4 WHERE id=1</frame></executionStack></process>
</process-list><resource-list><keylock objectname="t"><owner-list><owner id="b" mode="X"/></owner-list>
<waiter-list><waiter id="a" mode="X"/></waiter-list></keylock></resource-list></deadlock>`}
}

func TestDeadlockInfo_UnidentifiedStatements(t *testing.T) {
	first := unidentifiedDeadlock(-time.Minute, "SELECT 1 AS left_prefix")
	second := unidentifiedDeadlock(-2*time.Minute, "SELECT 1 AS right_prefix")
	server := deadlockServer{
		health: runningSession(time.Hour, first, second),
		extra:  runningSession(time.Hour, first), // a second copy counts only once
	}

	rows := tableRows(t, server.request(t, deadlockRequest("deadlocks", -time.Hour), nil),
		"Deadlock", "Same Pattern", "Pattern", "Query", "Batch")
	require.Len(t, rows, 6)
	for _, row := range rows {
		assert.Nil(t, row[1])
		assert.Nil(t, row[2])
	}
	assert.Equal(t, []any{"Session 51", nil, nil, nil, "SELECT 1 AS left_prefix"}, rows[1])
	assert.Equal(t, []any{"Session 51", nil, nil, nil, "SELECT 1 AS right_prefix"}, rows[4])
	assert.Equal(t, "UPDATE t SET v=4 WHERE id=1", rows[2][3])

	summary := server.request(t, deadlockRequest("patterns", -time.Hour), nil)
	patterns := tableRows(t, summary, "Queries", "Deadlocks", "Victims")
	require.Len(t, patterns, 1)
	assert.Contains(t, patterns[0][0], "Unidentified statements")
	assert.Contains(t, patterns[0][0], "2 deadlocks")
	assert.NotContains(t, patterns[0][0], "prefix")
	assert.Nil(t, patterns[0][1])
	assert.Nil(t, patterns[0][2])
	assert.Empty(t, summary.Message)
}

func TestDeadlockInfo_Notices(t *testing.T) {
	const day = 24 * time.Hour
	stopped := func(files ...time.Duration) eventSessionState {
		return eventSessionState{
			exists:  true,
			stopped: true,
			files:   files,
		}
	}
	type notice struct {
		name string
		at   any // a time.Duration, or nil
		text string
	}

	tests := map[string]struct {
		server deadlockServer
		change func(*router)
		after  time.Duration
		before time.Duration
		want   []notice
	}{
		"complete": {
			server: deadlockServer{
				health: runningSession(10 * day),
			},
			after: -day,
		},
		"complete because of the other event session": {
			server: deadlockServer{
				health: runningSession(time.Hour),
				extra:  runningSession(10 * day),
			},
			after: -day,
		},
		"SQL Server deleted older files": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
					files:   []time.Duration{-3 * time.Hour, -time.Hour},
				},
			},
			after: -5 * time.Hour,
			want: []notice{
				{"Not recorded", -5 * time.Hour, "For 2h 0m from this time: No older records were available to Netdata."},
			},
		},
		"SQL Server deleted a file during the read": {
			server: deadlockServer{
				health: eventSessionState{
					exists:       true,
					started:      -10 * day,
					files:        []time.Duration{-30 * time.Hour, -3 * time.Hour},
					firstDeleted: true,
				},
			},
			after: -5 * time.Hour,
			want: []notice{
				{"Not recorded", -5 * time.Hour, "For 2h 0m from this time: No older records were available to Netdata."},
			},
		},
		"SQL Server deleted a file after the read of its deadlocks": {
			server: deadlockServer{
				health: eventSessionState{
					exists:       true,
					started:      -10 * day,
					files:        []time.Duration{-30 * time.Hour, -3 * time.Hour},
					deadlocks:    []deadlockEvent{{at: -28 * time.Hour}},
					firstDeleted: true,
				},
			},
			after: -5 * time.Hour,
			want: []notice{
				{
					"No deadlocks",
					-28 * time.Hour,
					"The selected timeframe has no deadlocks. This is the time of the latest one on record.",
				},
			},
		},
		"retained records from an earlier run": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -2 * time.Hour,
					files:   []time.Duration{-30 * time.Hour, -2 * time.Hour},
				},
			},
			after: -day,
			want: []notice{
				{"May be incomplete", -day, "For 22h 0m from this time: Netdata cannot verify deadlock recording before the current event sessions started."},
			},
		},
		"only an earlier run of the other event session has records": {
			server: deadlockServer{
				health: runningSession(time.Hour),
				extra: eventSessionState{
					exists:  true,
					started: -2 * time.Hour,
					files:   []time.Duration{-3 * day, -2 * time.Hour},
				},
			},
			after: -day,
			want: []notice{
				{
					"May be incomplete",
					-day,
					`For 22h 0m from this time: Netdata cannot verify deadlock recording before the current event sessions started.`,
				},
			},
		},
		"SQL Server lost events": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
					files:   []time.Duration{-10 * day},
					dropped: 3,
				},
			},
			after: -day,
			want: []notice{
				{
					"May be incomplete",
					-day,
					`For 1d 0h from this time: SQL Server dropped events or buffers from "system_health". Deadlocks may be missing.`,
				},
			},
		},
		"SQL Server lost events that the other event session has": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
					files:   []time.Duration{-10 * day},
					dropped: 3,
				},
				extra: runningSession(2 * day),
			},
			after: -day,
		},
		"the event session has a filter": {
			server: deadlockServer{
				health: eventSessionState{
					exists:   true,
					started:  -10 * day,
					files:    []time.Duration{-10 * day},
					filtered: true,
				},
			},
			after: -day,
			want: []notice{
				{
					"May be incomplete",
					-day,
					`For 1d 0h from this time: The event session "system_health" has a filter for deadlocks.`,
				},
			},
		},
		"the event session does not record deadlocks": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
					files:   []time.Duration{-10 * day},
					noEvent: true,
				},
			},
			after: -day,
			want: []notice{
				{
					"May be incomplete",
					-day,
					`For 1d 0h from this time: The event session "system_health" does not record deadlocks.`,
				},
			},
		},
		"stopped session with older files": {
			server: deadlockServer{health: stopped(-3 * day)},
			after:  -day,
			want: []notice{
				{"May be incomplete", -day, "For 1d 0h from this time: The event session \"system_health\" is stopped. Its earlier coverage is unknown."},
			},
		},
		"the other event session writes no file": {
			server: deadlockServer{
				health: runningSession(10 * day),
				extra: eventSessionState{
					exists: true,
					noFile: true,
				},
			},
			after: -day,
			want: []notice{
				{"May be incomplete", nil, `The event session "netdata_deadlocks" writes no event file.`},
			},
		},
		"the files of the other event session are not readable": {
			server: deadlockServer{
				health: runningSession(10 * day),
				extra: eventSessionState{
					exists:   true,
					filesErr: mssqlDriver.Error{Number: 25718},
				},
			},
			after: -day,
			want: []notice{
				{"May be incomplete", nil, `Cannot read the event session "netdata_deadlocks" (SQL Server error 25718).`},
			},
		},
		"unreadable report in the window": {
			server: deadlockServer{
				health: runningSession(10*day, deadlockEvent{at: -time.Hour, text: "<event/>"}),
			},
			after: -day,
			want:  []notice{{"May be incomplete", nil, "Netdata could not read 1 deadlock record."}},
		},
		"the latest deadlock is older": {
			server: deadlockServer{
				health: runningSession(10*day, deadlockEvent{at: -5 * day}, deadlockEvent{at: -3 * day}),
			},
			after: -day,
			want: []notice{
				{
					"No deadlocks",
					-3 * day,
					"The selected timeframe has no deadlocks. This is the time of the latest one on record.",
				},
			},
		},
		"the ring buffer has room for a short time": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
				},
				ring: `<RingBufferTarget truncated="0" eventCount="1"><event name="wait_info" timestamp="` +
					deadlockTime(-4*time.Hour).UTC().Format(eventTimeLayout) + `"></event></RingBufferTarget>`,
			},
			change: func(r *router) { r.cfg.DeadlockInfo.UseRingBuffer = true },
			after:  -5 * time.Hour,
			want: []notice{
				{"Not recorded", -5 * time.Hour, "For 1h 0m from this time: The ring buffer of SQL Server has no older records."},
			},
		},
		"SQL Server cannot open the files": {
			server: deadlockServer{
				health: eventSessionState{
					exists:   true,
					started:  -10 * day,
					filesErr: mssqlDriver.Error{Number: 25718},
				},
				ring: `<RingBufferTarget truncated="0" eventCount="1"><event name="wait_info" timestamp="` +
					deadlockTime(-4*time.Hour).UTC().Format(eventTimeLayout) + `"></event></RingBufferTarget>`,
			},
			after: -5 * time.Hour,
			want: []notice{
				{
					"Not recorded",
					-5 * time.Hour,
					`For 1h 0m from this time: SQL Server could not read all files of the event session "system_health" (error 25718). ` +
						"Its ring buffer has no older records.",
				},
			},
		},
		"ring report has no readable time": {
			server: deadlockServer{
				health: eventSessionState{exists: true, started: -day, noFile: true},
				ring:   "<RingBufferTarget truncated=\"0\"><event name=\"xml_deadlock_report\" timestamp=\"invalid\"></event></RingBufferTarget>",
			},
			after: -time.Hour,
			want:  []notice{{"May be incomplete", nil, "Netdata could not read 1 deadlock record."}},
		},
		"SQL Server cut the ring buffer": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
				},
				ring: `<RingBufferTarget truncated="1" eventCount="1"><event name="wait_info" timestamp="` +
					deadlockTime(-10*time.Hour).UTC().Format(eventTimeLayout) + `"></event><event name="xml_dea`,
			},
			change: func(r *router) { r.cfg.DeadlockInfo.UseRingBuffer = true },
			after:  -5 * time.Hour,
			want: []notice{
				{
					"May be incomplete",
					-5 * time.Hour,
					"For 5h 0m from this time: SQL Server returned only a part of the ring buffer of its event session.",
				},
			},
		},
		"a timeframe in the past": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -10 * day,
					files:   []time.Duration{-3 * time.Hour},
				},
			},
			after:  -8 * time.Hour,
			before: -6 * time.Hour,
			want: []notice{
				{"Not recorded", -8 * time.Hour, "For 2h 0m from this time: No older records were available to Netdata."},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			response := test.server.request(t, deadlockRequest("", test.after, test.before), test.change)

			var want [][]any
			for _, n := range test.want {
				var at any
				if n.at != nil {
					at = deadlockTime(n.at.(time.Duration)).UnixMilli()
				}
				want = append(want, []any{n.name, at, n.text})
			}
			got := tableRows(t, response, "Deadlock", "Time", "Query")
			for _, row := range got { // a timeframe up to now is some milliseconds longer
				row[2] = strings.Replace(row[2].(string), " 1s from this time", " 0s from this time", 1)
			}
			assert.ElementsMatch(t, want, got)
		})
	}
}

func TestDeadlockInfo_PastRunsCannotEstablishCoverage(t *testing.T) {
	for name, session := range map[string]eventSessionState{
		"stopped":       {stopped: true},
		"filtered":      {filtered: true},
		"missing event": {noEvent: true},
		"restarted":     {started: -time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			session.exists = true
			session.files = []time.Duration{-3 * time.Hour}
			session.deadlocks = []deadlockEvent{{at: -2 * time.Hour, text: eventText(t, -2*time.Hour, "procedures")}}
			server := deadlockServer{health: session}
			got := server.request(t, deadlockRequest("", -4*time.Hour, -90*time.Minute), nil)
			assert.Equal(t, [][]any{{"Not recorded"}, {"May be incomplete"}, {"2 sessions, 1 victim"}, {"Session 93"}, {"Session 70"}}, tableRows(t, got, "Deadlock"))
		})
	}
}

func TestDeadlockInfo_RingBuffer(t *testing.T) {
	event := eventText(t, -20*time.Minute, "procedures")
	ring := `<RingBufferTarget truncated="0" eventCount="2"><event name="wait_info" timestamp="` +
		deadlockTime(-9*time.Hour).UTC().Format(eventTimeLayout) + `"><data name="x"></data></event>` + event +
		eventText(t, -3*time.Hour, "three_sessions") + `</RingBufferTarget>`
	tests := map[string]struct {
		health eventSessionState
		change func(*router)
	}{
		"configured": {
			health: eventSessionState{
				exists:  true,
				started: -10 * time.Hour,
			},
			change: func(r *router) { r.cfg.DeadlockInfo.UseRingBuffer = true },
		},
		"no event file": {
			health: eventSessionState{
				exists:  true,
				started: -10 * time.Hour,
				noFile:  true,
			},
		},
		"SQL Server cannot open its files": {
			health: eventSessionState{
				exists:   true,
				started:  -10 * time.Hour,
				filesErr: mssqlDriver.Error{Number: 25718},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			response := deadlockServer{
				health: test.health,
				ring:   ring,
			}.request(t, deadlockRequest("", -time.Hour), test.change)

			assert.Equal(
				t,
				[][]any{{"2 sessions, 1 victim"}, {"Session 93"}, {"Session 70"}},
				tableRows(t, response, "Deadlock"),
			)
		})
	}
}

func TestDeadlockInfo_RingCoversEmptyWindowAfterFileFailure(t *testing.T) {
	server := deadlockServer{
		health: eventSessionState{exists: true, started: -4 * time.Hour, filesErr: mssqlDriver.Error{Number: 25718}},
		ring:   `<RingBufferTarget truncated="0">` + eventText(t, -3*time.Hour, "procedures") + `</RingBufferTarget>`,
	}
	for view, column := range map[string]string{"deadlocks": "Deadlock", "patterns": "Queries"} {
		resp := server.request(t, deadlockRequest(view, -time.Hour), nil)
		rows := tableRows(t, resp, column)
		require.Len(t, rows, 1)
		assert.Contains(t, rows[0][0], "No deadlocks")
	}
}

func TestDeadlockInfo_LimitsTheList(t *testing.T) {
	history := newDeadlockHistory(deadlockViewList)
	history.limit = 10 // three deadlocks of two sessions
	summary := newDeadlockHistory(deadlockViewPatterns)
	for minute := range 20 {
		at := time.Duration(-60+minute) * time.Minute
		text := strings.ReplaceAll(eventText(t, at, "procedures"), "7891", fmt.Sprint(8000+minute))
		stamp := deadlockTime(at).UTC().Format(eventTimeLayout)
		history.add(stamp, text, nil, time.Time{}, time.Time{})
		summary.add(stamp, text, nil, time.Time{}, time.Time{})
	}
	history.trim()

	rows := history.deadlockRows()
	require.Len(t, rows, 1+3*3)
	assert.Equal(t, "More deadlocks", rows[0].name)
	assert.Contains(t, rows[0].notice, "17 deadlocks at or before this time")
	assert.True(t, rows[0].at.Equal(deadlockTime(-43*time.Minute)))
	assert.True(t, rows[1].at.Equal(deadlockTime(-41*time.Minute)))
	assert.Equal(t, 20, rows[1].repeats)
	assert.Nil(t, history.patterns)
	assert.Nil(t, summary.repeats)
	assert.Empty(t, summary.deadlocks)
	patterns := summary.patternRows()
	require.Len(t, patterns, 1)
	assert.Equal(t, rows[1].deadlock.patternID, patterns[0].pattern.ID)
	assert.Equal(t, 20, patterns[0].pattern.deadlocks)
	assert.Equal(t, 20, patterns[0].pattern.victims)

	// A single deadlock may exceed the budget. Keep its summary and every session.
	history.limit = 2
	history.trim()
	rows = history.deadlockRows()
	require.Len(t, rows, 1+3)
	assert.Contains(t, rows[0].notice, "19 deadlocks at or before this time")
	assert.True(t, rows[1].at.Equal(deadlockTime(-41*time.Minute)))
	assert.Equal(t, "Session 93", rows[2].name)
	assert.Equal(t, "Session 70", rows[3].name)
}

func TestDeadlockInfo_ListKeepsNewestGroupsInOrder(t *testing.T) {
	h := newDeadlockHistory(deadlockViewList)
	h.limit = 7
	add := func(at time.Duration, graph string) {
		text := strings.Replace(eventText(t, at, graph), "<deadlock>", fmt.Sprintf("<deadlock><!-- %d -->", at), 1)
		h.add(deadlockTime(at).UTC().Format(eventTimeLayout), text, nil, time.Time{}, time.Time{})
	}
	// The first source fills four rows and the next group cannot fit. Force an intermediate trim.
	for minute := 1; minute <= 4; minute++ {
		add(-time.Duration(minute)*time.Minute, "three_sessions")
	}
	// The second source has an older, smaller group. It cannot leapfrog an omitted deadlock.
	add(-5*time.Minute, "procedures")
	h.trim()
	rows := h.deadlockRows()
	require.Len(t, rows, 1+4)
	assert.Contains(t, rows[0].notice, "4 deadlocks at or before this time")
	assert.True(t, rows[0].at.Equal(deadlockTime(-time.Minute)))
	assert.Equal(t, 4, rows[1].repeats)

	// A later arrival ahead of the cutoff can still fit. Count its omitted repeat too.
	add(-90*time.Second, "procedures")
	h.trim()
	rows = h.deadlockRows()
	require.Len(t, rows, 1+4+3)
	assert.True(t, rows[0].at.Equal(deadlockTime(-90*time.Second)))
	assert.Equal(t, 2, rows[5].repeats)
}

// The oldest pattern repeats twice. Its groups do not fit in the
// chronological list, but it must rank first when counting the full range.
func TestDeadlockInfo_ResponseLimits(t *testing.T) {
	const oldest = -30 * time.Minute
	base := eventText(t, oldest, "procedures")
	health := runningSession(time.Hour, unidentifiedDeadlock(oldest-time.Minute, "SELECT earlier"), deadlockEvent{at: oldest, text: base})
	for i := 1; i <= 501; i++ {
		at := oldest + time.Duration(i)*time.Second
		text := strings.Replace(base, deadlockTime(oldest).UTC().Format(eventTimeLayout), deadlockTime(at).UTC().Format(eventTimeLayout), 1)
		if i == 1 {
			text = strings.ReplaceAll(text, "7891", "7001")
		} else {
			text = strings.ReplaceAll(text, "shop.dbo.orders", fmt.Sprintf("shop.dbo.orders%d", i))
		}
		health.deadlocks = append(health.deadlocks, deadlockEvent{at: at, text: text})
	}
	server := deadlockServer{health: health}
	list := tableRows(t, server.request(t, deadlockRequest(""), nil), "Deadlock", "Same Pattern")
	require.Len(t, list, 1+333*3) // warning and the newest whole groups of three rows
	assert.Equal(t, "More deadlocks", list[0][0])
	for _, row := range list[1:] {
		assert.Equal(t, 1, row[1])
	}
	patterns := tableRows(t, server.request(t, deadlockRequest("patterns"), nil), "Queries", "Deadlocks", "First")
	require.Len(t, patterns, 2+500)
	assert.Contains(t, patterns[0][0], "Unidentified statements")
	assert.Contains(t, patterns[0][0], "1 deadlock ")
	assert.Contains(t, patterns[1][0], "More deadlocks. 1 row omitted")
	assert.Equal(t, 2, patterns[2][1])
	assert.Equal(t, deadlockTime(oldest).UnixMilli(), patterns[2][2])
}

func TestDeadlockInfo_Errors(t *testing.T) {
	denied := mssqlDriver.Error{
		Number:  297,
		Message: "VIEW SERVER STATE permission was denied",
	}
	failed := func(health eventSessionState) deadlockServer { return deadlockServer{health: health} }
	tests := map[string]struct {
		server  deadlockServer
		change  func(*router)
		status  int
		message string
	}{
		"no permission": {
			server:  deadlockServer{health: eventSessionState{err: denied}, missingPermission: true},
			status:  403,
			message: missingServerPermission("monitoring", "VIEW SERVER PERFORMANCE STATE"),
		},
		"no permission for the files": {
			server:  deadlockServer{health: eventSessionState{exists: true, filesErr: denied}, missingPermission: true},
			status:  403,
			message: missingServerPermission("monitoring", "VIEW SERVER PERFORMANCE STATE"),
		},
		"timeout": {
			server:  failed(eventSessionState{err: context.DeadlineExceeded}),
			status:  504,
			message: "functions.deadlock_info.timeout",
		},
		"canceled": {
			server:  failed(eventSessionState{exists: true, filesErr: context.Canceled}),
			status:  499,
			message: "canceled",
		},
		"another error": {
			server:  failed(eventSessionState{exists: true, filesErr: errors.New("boom")}),
			status:  500,
			message: "boom",
		},
		"no event session": {
			status:  503,
			message: "no event session that records deadlocks",
		},
		"neither files nor a ring buffer": {
			server: deadlockServer{
				health: eventSessionState{
					exists:   true,
					filesErr: mssqlDriver.Error{Number: 25718, Message: "no such file"},
				},
				ring: "",
			},
			status:  500,
			message: "no such file",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			router := newTestRouter(db)
			router.deps.(*testDeps).info = ServerInfo{
				MajorVersion: 16,
			}
			mock.MatchExpectationsInOrder(true)
			test.server.expect(mock, false)

			response := router.HandleRaw(t.Context(), deadlockRequest("", -time.Hour))

			assert.Equal(t, test.status, response.Status)
			assert.Contains(t, response.Message, test.message)
		})
	}
}

func TestDeadlockInfo_WithoutQueries(t *testing.T) {
	tests := map[string]struct {
		req     funcapi.RawMethodRequest
		change  func(*router)
		status  int
		message string
	}{
		"info": {
			req: funcapi.RawMethodRequest{
				Method: deadlockInfoMethodID,
				Info:   true,
			},
			status: 200,
		},
		"disabled": {
			req:     deadlockRequest(""),
			change:  func(r *router) { r.cfg.DeadlockInfo.Disabled = true },
			status:  503,
			message: "disabled",
		},
		"Azure SQL Database": {
			req:     deadlockRequest(""),
			change:  func(r *router) { r.deps.(*testDeps).info = ServerInfo{AzureSQLDatabase: true} },
			status:  503,
			message: "Azure SQL Database",
		},
		"unknown view": {
			req:     deadlockRequest("graph"),
			status:  400,
			message: `unknown view "graph"`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, _, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			router := newTestRouter(db)
			if test.change != nil {
				test.change(router)
			}

			response := router.HandleRaw(t.Context(), test.req)

			assert.Equal(t, test.status, response.Status)
			assert.Contains(t, response.Message, test.message)
		})
	}
}

func TestDeadlockInfo_TimeframeFilter(t *testing.T) {
	text := func(at time.Duration) string { return deadlockTime(at).UTC().Format(eventTimeLayout) }
	tests := map[string]struct {
		timeframe   []time.Duration
		from, to    string
		server      ServerInfo
		dual, match bool
	}{
		"native SQL Server 2014 needs full graphs": {
			timeframe: []time.Duration{-time.Hour}, server: ServerInfo{MajorVersion: 12},
			dual: true, to: "~",
		},
		"Managed Instance 12 supports large digests": {
			timeframe: []time.Duration{-time.Hour}, server: ServerInfo{MajorVersion: 12, AzureSQLManagedInstance: true},
			dual: true, match: true, from: text(-time.Hour), to: "~",
		},
		"native SQL Server 2016 supports large digests": {
			timeframe: []time.Duration{-time.Hour}, server: ServerInfo{MajorVersion: 13},
			dual: true, match: true, from: text(-time.Hour), to: "~",
		},
		"up to now": {
			timeframe: []time.Duration{-time.Hour},
			from:      text(-time.Hour),
			to:        "~",
		},
		"in the past": {
			timeframe: []time.Duration{-2 * time.Hour, -time.Hour},
			from:      text(-2 * time.Hour),
			to:        text(-time.Hour),
		},
		"all": {
			to: "~",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			mock.MatchExpectationsInOrder(false)
			mock.ExpectQuery("sys.server_event_sessions").WithArgs("system_health", "xml_deadlock_report").
				WillReturnRows(sqlmock.NewRows(make([]string, 9)).AddRow(time.Now(), 0, "health", true, false, nil, nil, nil, healthSessionName))
			eventSessionState{exists: test.dual}.expectSession(mock, "netdata_deadlocks", deadlockEventName)
			mock.ExpectQuery("WHERE f.object_name").WithArgs("health_0_*.xel", test.from, test.to, test.match).
				WillReturnError(errors.New("done"))

			router := newTestRouter(db)
			router.deps.(*testDeps).info = test.server
			response := router.HandleRaw(t.Context(), deadlockRequest("", test.timeframe...))

			assert.Equal(t, 500, response.Status)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestDeadlockInfo_OptionalFailures(t *testing.T) {
	failure := mssqlDriver.Error{Number: 1205, Message: "deadlock victim"}
	for name, tc := range map[string]struct {
		extra  eventSessionState
		status int
	}{
		"metadata error":      {eventSessionState{err: failure}, 200},
		"file error":          {eventSessionState{exists: true, filesErr: failure}, 200},
		"lookup canceled":     {eventSessionState{err: context.Canceled}, 499},
		"read timed out":      {eventSessionState{exists: true, filesErr: context.DeadlineExceeded}, 504},
		"connection lost":     {eventSessionState{exists: true, filesErr: sql.ErrConnDone}, 500},
		"stream interrupted":  {eventSessionState{exists: true, rowErr: mssqlDriver.StreamError{InnerError: io.ErrUnexpectedEOF}}, 500},
		"network read failed": {eventSessionState{exists: true, rowErr: &net.OpError{Op: "read", Err: errors.New("connection reset")}}, 500},
		"fatal server error":  {eventSessionState{exists: true, oldestErr: mssqlDriver.ServerError{}}, 500},
		"retention EOF":       {eventSessionState{exists: true, oldestErr: io.EOF}, 500},
	} {
		t.Run(name, func(t *testing.T) {
			server := deadlockServer{
				health: runningSession(time.Hour, deadlockEvent{at: -time.Minute, text: eventText(t, -time.Minute, "procedures")}),
				extra:  tc.extra,
			}
			resp := server.request(t, deadlockRequest("", -time.Hour), nil)
			require.Equal(t, tc.status, resp.Status)
			if tc.status == 200 {
				assert.Equal(t, [][]any{{"May be incomplete"}, {"2 sessions, 1 victim"}, {"Session 93"}, {"Session 70"}}, tableRows(t, resp, "Deadlock"))
				assert.Contains(t, tableRows(t, resp, "Query")[0][0], "1205")
			}
		})
	}
}

func TestDeadlockInfo_EmptyIncompleteWindow(t *testing.T) {
	for name, server := range map[string]deadlockServer{
		"unreadable":        {health: runningSession(time.Hour, deadlockEvent{at: -30 * time.Minute, text: "<event/>"})},
		"outside retention": {health: runningSession(10*time.Minute, deadlockEvent{at: -time.Minute})},
		"optional failure": {
			health: runningSession(3*time.Hour, deadlockEvent{at: -2 * time.Hour}),
			extra:  eventSessionState{exists: true, filesErr: errors.New("unavailable")},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for view, column := range map[string]string{"deadlocks": "Deadlock", "patterns": "Queries"} {
				resp := server.request(t, deadlockRequest(view, -time.Hour, -15*time.Minute), nil)
				rows := tableRows(t, resp, column)
				require.NotEmpty(t, rows)
				for _, row := range rows {
					assert.NotContains(t, row[0], "No deadlocks")
				}
			}
		})
	}
}

func TestDeadlockInfo_GraphTimeAcrossWindows(t *testing.T) {
	const cut = -20 * time.Minute
	for name, tc := range map[string]struct {
		healthAt, extraAt     time.Duration
		ring, legacy, managed bool
	}{
		"health first":        {healthAt: cut - time.Millisecond, extraAt: cut},
		"optional first":      {healthAt: cut, extraAt: cut - time.Millisecond},
		"ring":                {healthAt: cut - time.Millisecond, extraAt: cut, ring: true},
		"Managed Instance 12": {healthAt: cut - time.Millisecond, extraAt: cut, managed: true},
		"SQL Server 2014":     {healthAt: cut - time.Millisecond, extraAt: cut, legacy: true},
	} {
		t.Run(name, func(t *testing.T) {
			read := func(from, to time.Duration) [][]any {
				event := func(at time.Duration) deadlockEvent {
					e := deadlockEvent{at: at, text: eventText(t, at, "procedures")}
					if !tc.legacy {
						e.digest = fileGraphDigest(t, e.text)
						if at < from || at >= to {
							e.text = ""
						}
					}
					return e
				}
				server := deadlockServer{
					health: runningSession(time.Hour, event(tc.healthAt)),
					extra:  runningSession(time.Hour, event(tc.extraAt)),
				}
				if tc.ring {
					server.ring = "<RingBufferTarget truncated=\"0\"><event name=\"other\" timestamp=\"" + deadlockTime(-time.Hour).UTC().Format(eventTimeLayout) + "\"></event>" + eventText(t, tc.healthAt, "procedures") + "</RingBufferTarget>"
				}
				resp := server.request(t, deadlockRequest("patterns", from, to), func(r *router) {
					r.cfg.DeadlockInfo.UseRingBuffer = tc.ring
					if tc.legacy || tc.managed {
						r.deps.(*testDeps).info = ServerInfo{MajorVersion: 12, AzureSQLManagedInstance: tc.managed}
					}
				})
				return tableRows(t, resp, "Deadlocks", "First")
			}
			when := deadlockTime(tc.healthAt).UnixMilli()
			counted := [][]any{{1, when}}
			empty := [][]any{{nil, when}}
			before, after := counted, empty
			if tc.healthAt >= cut {
				before, after = empty, counted
			}
			assert.Equal(t, before, read(cut-time.Minute, cut))
			assert.Equal(t, after, read(cut, cut+time.Minute))
			assert.Equal(t, counted, read(cut-time.Minute, cut+time.Minute))
			assert.Equal(t, empty, read(cut-time.Hour/2, cut-time.Minute))
		})
	}
}

func TestDeadlockInfo_BeforeRetentionWithoutAfter(t *testing.T) {
	server := deadlockServer{health: runningSession(time.Hour, deadlockEvent{at: -30 * time.Minute})}
	for view, column := range map[string]string{"deadlocks": "Deadlock", "patterns": "Queries"} {
		req := deadlockRequest(view)
		req.Args = append(req.Args, "before:-7200")
		rows := tableRows(t, server.request(t, req, nil), column)
		require.Len(t, rows, 2)
		assert.Contains(t, rows[0][0], "Not recorded")
		assert.Contains(t, rows[1][0], "Latest report")
	}
}

func TestDeadlockInfo_FallbackBeforeRetainedRecords(t *testing.T) {
	const day = 24 * time.Hour
	health := runningSession(day, deadlockEvent{at: -12 * time.Hour})
	health.oldestErr = mssqlDriver.Error{Number: 25718}
	server := deadlockServer{
		health: health,
		ring: "<RingBufferTarget truncated=\"0\"><event name=\"other\" timestamp=\"" +
			deadlockTime(-time.Hour).UTC().Format(eventTimeLayout) + "\"></event></RingBufferTarget>",
	}
	for view, column := range map[string]string{"deadlocks": "Query", "patterns": "Queries"} {
		beforeOnly := deadlockRequest(view)
		beforeOnly.Args = append(beforeOnly.Args, "before:-172800")
		for _, req := range []funcapi.RawMethodRequest{beforeOnly, deadlockRequest(view, -3*day, -2*day)} {
			rows := tableRows(t, server.request(t, req, nil), column)
			require.NotEmpty(t, rows)
			assert.Contains(t, rows[0][0], "25718")
			assert.Contains(t, rows[0][0], "ring buffer")
		}
	}
}

func TestDeadlockInfo_LateHealthFailure(t *testing.T) {
	const at = -time.Minute
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"query failed":      {mssqlDriver.Error{Number: 1205}, 200},
		"permission denied": {mssqlDriver.Error{Number: 297}, 403},
		"lost connection":   {io.ErrUnexpectedEOF, 500},
		"deadline":          {context.DeadlineExceeded, 504},
		"canceled":          {context.Canceled, 499},
	} {
		for _, retention := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/retention=%t", name, retention), func(t *testing.T) {
				health := runningSession(time.Hour, deadlockEvent{at: at, text: eventText(t, at, "procedures")})
				if retention {
					health.oldestErr = tc.err
				} else {
					health.rowErr = tc.err
				}
				server := deadlockServer{health: health}
				for view, column := range map[string]string{"deadlocks": "Deadlock", "patterns": "Deadlocks"} {
					resp := server.request(t, deadlockRequest(view, -time.Hour), nil)
					require.Equal(t, tc.status, resp.Status)
					if tc.status != 200 {
						continue
					}
					rows := tableRows(t, resp, column)
					if view == "deadlocks" {
						assert.Contains(t, rows, []any{"2 sessions, 1 victim"})
						assert.Contains(t, rows, []any{"May be incomplete"})
						assert.NotContains(t, rows, []any{"Not recorded"})
					} else {
						assert.Contains(t, rows, []any{1})
						assert.Contains(t, tableRows(t, resp, "Queries")[0][0], "May be incomplete")
					}
				}
			})
		}
	}
}

func TestDeadlockInfo_RingReadErrorAfterFileFailure(t *testing.T) {
	server := deadlockServer{
		health: eventSessionState{exists: true, filesErr: mssqlDriver.Error{Number: 25718, Message: "missing health files"}},
		ring:   mssqlDriver.Error{Number: 1205, Message: "ring read interrupted"},
	}
	resp := server.request(t, deadlockRequest("", -time.Hour), nil)
	assert.Equal(t, 500, resp.Status)
	assert.Contains(t, resp.Message, "missing health files")
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"permission":      {mssqlDriver.Error{Number: 297}, 403},
		"deadline":        {context.DeadlineExceeded, 504},
		"connection lost": {sql.ErrConnDone, 500},
	} {
		t.Run(name, func(t *testing.T) {
			failed := server
			failed.ring = tc.err
			resp := failed.request(t, deadlockRequest("", -time.Hour), nil)
			assert.Equal(t, tc.status, resp.Status)
			assert.NotContains(t, resp.Message, "missing health files")
		})
	}
	server.extra = runningSession(time.Hour, deadlockEvent{at: -time.Minute, text: eventText(t, -time.Minute, "procedures")})
	resp = server.request(t, deadlockRequest("", -time.Hour), nil)
	require.Equal(t, 200, resp.Status)
	rows := tableRows(t, resp, "Deadlock", "Query")
	assert.Contains(t, rows, []any{"2 sessions, 1 victim", nil})
	assert.Contains(t, rows[0][1], "25718")
	assert.Contains(t, rows[0][1], "ring buffer")
}

func TestDeadlockInfo_LateOptionalFailure(t *testing.T) {
	const at = -12 * time.Hour
	failure := mssqlDriver.Error{Number: 1205}
	for name, health := range map[string]eventSessionState{"with health": runningSession(time.Hour), "only optional": {}} {
		for _, late := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/oldest=%t", name, late), func(t *testing.T) {
				extra := runningSession(24*time.Hour, deadlockEvent{at: at, text: eventText(t, at, "procedures")})
				if late {
					extra.oldestErr = failure
				} else {
					extra.rowErr = failure
				}
				server := deadlockServer{health: health, extra: extra}
				resp := server.request(t, deadlockRequest("", -24*time.Hour), nil)
				rows := tableRows(t, resp, "Deadlock", "Query")
				var warning bool
				for _, row := range rows {
					assert.NotEqual(t, "Not recorded", row[0])
					if row[0] == "May be incomplete" && strings.Contains(row[1].(string), "1205") {
						warning = true
					}
				}
				assert.True(t, warning)
				assert.Contains(t, rows, []any{"2 sessions, 1 victim", nil})
			})
		}
	}
}

// SQL Server hashes the graph as nvarchar, without the XE envelope.
func fileGraphDigest(t *testing.T, event string) []byte {
	_, graph, ok := strings.Cut(event, "<value>")
	require.True(t, ok)
	graph, _, ok = strings.Cut(graph, "</value>")
	require.True(t, ok)
	data, err := binary.Append(nil, binary.LittleEndian, utf16.Encode([]rune(strings.TrimSpace(graph))))
	require.NoError(t, err)
	digest := sha256.Sum256(data)
	return digest[:]
}

func TestDeadlockInfo_RingAndFilesShareIdentity(t *testing.T) {
	const at = -20 * time.Minute
	text := eventText(t, at, "procedures")
	digest := fileGraphDigest(t, text)
	ring := "<RingBufferTarget truncated=\"0\"><event name=\"other\" timestamp=\"" + deadlockTime(-time.Hour).UTC().Format(eventTimeLayout) + "\"></event>" + text + "</RingBufferTarget>"
	t.Run("file fails after returning the report", func(t *testing.T) {
		health := runningSession(time.Hour, deadlockEvent{at: at, text: text, digest: digest})
		health.oldestErr = mssqlDriver.Error{Number: 25718}
		server := deadlockServer{health: health, ring: ring, extra: runningSession(time.Hour)}
		rows := tableRows(t, server.request(t, deadlockRequest("patterns", -time.Hour), nil), "Deadlocks", "First")
		assert.Equal(t, [][]any{{1, deadlockTime(at).UnixMilli()}}, rows)
	})
	t.Run("file rows survive an unavailable ring", func(t *testing.T) {
		health := runningSession(time.Hour, deadlockEvent{at: at, text: text})
		health.rowErr = mssqlDriver.Error{Number: 25717}
		server := deadlockServer{health: health, ring: ""}
		rows := tableRows(t, server.request(t, deadlockRequest("", -time.Hour), nil), "Deadlock")
		assert.Contains(t, rows, []any{"May be incomplete"})
		assert.Contains(t, rows, []any{"2 sessions, 1 victim"})
	})
}

func TestDeadlockInfo_DedicatedSessionSurvivesMissingHealthTargets(t *testing.T) {
	const at = -5 * time.Minute
	for _, number := range []int32{25717, 25718} {
		t.Run(fmt.Sprint(number), func(t *testing.T) {
			server := deadlockServer{
				health: eventSessionState{exists: true, stopped: true, filesErr: mssqlDriver.Error{Number: number, Message: "health files unavailable"}},
				ring:   "",
				extra:  runningSession(2*time.Hour, deadlockEvent{at: at, text: eventText(t, at, "procedures")}),
			}
			list := tableRows(t, server.request(t, deadlockRequest("", -time.Hour), nil), "Deadlock", "Query")
			require.Len(t, list, 4)
			assert.Equal(t, "May be incomplete", list[0][0])
			assert.Contains(t, list[0][1], "system_health")
			assert.Contains(t, list[0][1], fmt.Sprint(number))
			assert.Equal(t, "2 sessions, 1 victim", list[1][0])
			patterns := tableRows(t, server.request(t, deadlockRequest("patterns", -time.Hour), nil), "Queries", "Deadlocks")
			require.Len(t, patterns, 2)
			assert.Contains(t, patterns[0][0], "system_health")
			assert.Equal(t, 1, patterns[1][1])
		})
	}
}

func TestDeadlockInfo_OnlyDedicatedSessionFails(t *testing.T) {
	for name, tc := range map[string]struct {
		server  deadlockServer
		status  int
		message string
	}{
		"lookup denied": {
			server: deadlockServer{extra: eventSessionState{err: mssqlDriver.Error{Number: 297}}, missingPermission: true},
			status: 403, message: missingServerPermission("monitoring", "VIEW SERVER PERFORMANCE STATE"),
		},
		"missing files": {
			server: deadlockServer{extra: eventSessionState{exists: true, filesErr: mssqlDriver.Error{Number: 25718, Message: "missing dedicated file"}}},
			status: 500, message: "missing dedicated file",
		},
		"missing ring and failed dedicated read": {
			server: deadlockServer{health: eventSessionState{exists: true, noFile: true}, ring: "", extra: eventSessionState{exists: true, filesErr: errors.New("dedicated read failed")}},
			status: 500, message: "dedicated read failed",
		},
		"no file target": {
			server: deadlockServer{extra: eventSessionState{exists: true, noFile: true}},
			status: 503, message: "writes no event file",
		},
		"both absent": {status: 503, message: "no event session"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, view := range []string{"deadlocks", "patterns"} {
				resp := tc.server.request(t, deadlockRequest(view, -time.Hour), nil)
				assert.Equal(t, tc.status, resp.Status, view)
				assert.Contains(t, resp.Message, tc.message, view)
			}
		})
	}
}

func TestDeadlockInfo_HealthAndDedicatedFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		err     error
		status  int
		message string
	}{
		"both unavailable":    {errors.New("dedicated unavailable"), 500, "health files unavailable"},
		"dedicated timeout":   {context.DeadlineExceeded, 504, "timeout"},
		"dedicated cancelled": {context.Canceled, 499, "canceled"},
		"connection gone":     {sql.ErrConnDone, 500, sql.ErrConnDone.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			server := deadlockServer{
				health: eventSessionState{exists: true, stopped: true, filesErr: mssqlDriver.Error{Number: 25718, Message: "health files unavailable"}},
				ring:   "",
				extra:  eventSessionState{exists: true, filesErr: tc.err},
			}
			resp := server.request(t, deadlockRequest("", -time.Hour), nil)
			assert.Equal(t, tc.status, resp.Status)
			assert.Contains(t, resp.Message, tc.message)
		})
	}
}
