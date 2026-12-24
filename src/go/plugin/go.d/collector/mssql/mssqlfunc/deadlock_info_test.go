// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// deadlockServer is what SQL Server answers. Times are relative to the request.
type deadlockServer struct {
	health, extra eventSessionState
	heartbeats    []time.Duration // nil when nobody asks for them
	heartbeatErr  error
	ring          any // the text of the ring buffer, nil when nobody asks for it
}

// eventSessionState is an event session. The zero value is a server without it.
type eventSessionState struct {
	exists        bool
	noFile        bool
	noEvent       bool
	filtered      bool
	stopped       bool
	started       time.Duration
	dropped       int
	files         []time.Duration // when each was created, the oldest first
	deadlocks     []deadlockEvent // in the last file, or in the first one with firstDeleted
	firstDeleted  bool            // SQL Server deletes the first file after the read of the deadlocks
	err, filesErr error
}

type deadlockEvent struct {
	at   time.Duration
	text string // empty for one outside of the timeframe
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
	mock.ExpectQuery("FROM sys.databases").WillReturnRows(sqlmock.NewRows([]string{"id", "name"}).AddRow(5, "shop"))
	if s.health.expect(mock, "system_health", useRingBuffer) && s.ring != nil {
		rows := sqlmock.NewRows([]string{"target_data"})
		if s.ring != "" {
			rows.AddRow(s.ring)
		}
		mock.ExpectQuery("t.target_name = N'ring_buffer'").WillReturnRows(rows)
	}
	if s.health.err == nil {
		s.extra.expect(mock, "netdata_deadlocks", false)
	}
	if s.heartbeats != nil || s.heartbeatErr != nil {
		rows := sqlmock.NewRows([]string{"at"})
		for _, at := range s.heartbeats {
			rows.AddRow(deadlockTime(at).UTC().Format(eventTimeLayout))
		}
		query := mock.ExpectQuery("scheduler_monitor_system_health_ring_buffer_recorded").WithArgs("/log/system_health_0_*.xel")
		if s.heartbeatErr != nil {
			query.WillReturnError(s.heartbeatErr)
		} else {
			query.WillReturnRows(rows)
		}
	}
}

// expect returns whether the event session has no readable files.
func (s eventSessionState) expect(mock sqlmock.Sqlmock, name string, useRingBuffer bool) bool {
	fileName := func(created time.Duration) string {
		return fmt.Sprintf("/log/%s_0_%d.xel", name, deadlockTime(created).UnixNano()/100+116_444_736_000_000_000)
	}
	query := mock.ExpectQuery("FROM sys.server_event_sessions AS ses").WithArgs(name, "xml_deadlock_report")
	if s.err != nil {
		query.WillReturnError(s.err)
		return false
	}
	rows := sqlmock.NewRows(make([]string, 8))
	if s.exists {
		file, started, target := any("/log/"+name+".xel"), any(nil), any(nil)
		if s.noFile {
			file = nil
		}
		if !s.stopped {
			started = deadlockTime(s.started)
			if len(s.files) > 0 {
				target = `<EventFileTarget><File name="` + fileName(s.files[len(s.files)-1]) + `"/></EventFileTarget>`
			}
		}
		rows.AddRow(deadlockTime(s.started), 5000, file, !s.noEvent, s.filtered, started, s.dropped, target)
	}
	query.WillReturnRows(rows)
	if !s.exists {
		return false
	}
	if s.noFile || useRingBuffer {
		return true
	}

	rows = sqlmock.NewRows([]string{"file_name", "at", "event_data"}).
		AddRow("/log/"+name+"_0_other_0_134000000000000000.xel", "2020-01-01T00:00:00.000Z", "another event session")
	files := s.files
	if s.firstDeleted {
		files = s.files[1:]
	}
	for _, event := range s.deadlocks {
		text := any(nil)
		if event.text != "" {
			text = event.text
		}
		file := s.files[len(s.files)-1]
		if s.firstDeleted {
			file = s.files[0]
		}
		rows.AddRow(fileName(file), deadlockTime(event.at).UTC().Format(eventTimeLayout), text)
	}
	query = mock.ExpectQuery("WHERE f.object_name = N'xml_deadlock_report'").
		WithArgs("/log/"+name+"_0_*.xel", sqlmock.AnyArg(), sqlmock.AnyArg())
	if s.filesErr != nil {
		query.WillReturnError(s.filesErr)
		return true
	}
	query.WillReturnRows(rows)

	rows = sqlmock.NewRows([]string{"file_name"})
	if len(files) > 0 {
		rows.AddRow(fileName(files[0]))
	}
	mock.ExpectQuery("SELECT TOP \\(1\\) file_name").WithArgs("/log/" + name + "_0_*.xel").WillReturnRows(rows)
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

func TestDeadlockInfo_CompletesWhatTheGraphLacks(t *testing.T) {
	text := eventText(t, -20*time.Minute, "procedures")
	text = strings.ReplaceAll(text, ` currentdbname="shop"`, "")               // some versions write only the ID
	text = strings.ReplaceAll(text, "EXEC dbo.charge_customer", "EXEC &#x1;x") // not valid in XML
	server := deadlockServer{
		health: runningSession(10*time.Hour, deadlockEvent{at: -20 * time.Minute, text: text}),
	}

	response := server.request(t, deadlockRequest("", -time.Hour), nil)

	assert.Equal(
		t,
		[][]any{{"2 sessions, 1 victim", nil}, {"Session 93", "shop"}, {"Session 70", "shop"}},
		tableRows(t, response, "Deadlock", "Database"),
	)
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
	server := deadlockServer{
		health: runningSession(
			10*time.Hour,
			deadlockEvent{at: -50 * time.Minute, text: eventText(t, -50*time.Minute, "several_victims")},
			// The same graph at another time would be the same deadlock.
			deadlockEvent{at: -40 * time.Minute, text: strings.ReplaceAll(eventText(t, -40*time.Minute, "procedures"), "7891", "7001")},
			deadlockEvent{at: -20 * time.Minute, text: eventText(t, -20*time.Minute, "procedures")},
		),
	}

	response := server.request(t, deadlockRequest("patterns", -time.Hour), nil)

	at := func(minutes time.Duration) int64 { return deadlockTime(-minutes * time.Minute).UnixMilli() }
	assert.Equal(
		t,
		[][]any{
			{2, 2, at(40), at(20), "shop.dbo.customers, shop.dbo.orders", "billing-job, shop-web", "billing-job"},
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

func TestDeadlockInfo_Notices(t *testing.T) {
	const day = 24 * time.Hour
	beats := func(from, to time.Duration) []time.Duration {
		var beats []time.Duration
		for at := from; at <= to; at += time.Minute {
			beats = append(beats, at)
		}
		return beats
	}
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
				{"Not recorded", -5 * time.Hour, "For 2h 0m from this time: SQL Server has no older records."},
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
				{"Not recorded", -5 * time.Hour, "For 2h 0m from this time: SQL Server has no older records."},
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
		"short restarts": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -2 * time.Hour,
					files:   []time.Duration{-30 * time.Hour, -2 * time.Hour},
				},
				heartbeats: slices.Concat(
					beats(-30*time.Hour, -10*time.Hour),
					beats(-10*time.Hour+2*time.Minute, -2*time.Hour-20*time.Second),
					beats(-2*time.Hour+time.Minute, 0), // of the current run
				),
			},
			after: -day,
			want: []notice{
				{"Not recorded", -10 * time.Hour, "For 2m0s from this time: SQL Server or its event session was stopped for all or a part of this time."},
				{"Not recorded", -2*time.Hour - time.Minute, "For 1m0s from this time: SQL Server or its event session was stopped for all or a part of this time."},
			},
		},
		"SQL Server was down for a time": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -2 * time.Hour,
					files:   []time.Duration{-30 * time.Hour, -2 * time.Hour},
				},
				heartbeats: beats(-30*time.Hour, -3*time.Hour),
			},
			after: -day,
			want: []notice{
				{"Not recorded", -3 * time.Hour, "For 1h 0m from this time: SQL Server or its event session was stopped for all or a part of this time."},
			},
		},
		"nobody can tell whether an earlier run was complete": {
			server: deadlockServer{
				health: eventSessionState{
					exists:  true,
					started: -2 * time.Hour,
					files:   []time.Duration{-30 * time.Hour, -2 * time.Hour},
				},
				heartbeatErr: errors.New("too slow"),
			},
			after: -day,
			want: []notice{
				{
					"May be incomplete",
					-day,
					`For 22h 0m from this time: Netdata cannot tell whether the event session "system_health" ran all the time.`,
				},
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
					`For 22h 0m from this time: Netdata cannot tell whether the event session "netdata_deadlocks" ran all the time.`,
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
					`For 1d 0h from this time: SQL Server lost 3 events of the event session "system_health" since its start. ` +
						"Deadlocks can be among them.",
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
		"the event session does not run": {
			server: deadlockServer{
				health:     stopped(-3 * day),
				heartbeats: beats(-3*day, -2*time.Hour),
			},
			after: -day,
			want: []notice{
				{"Not recorded", -2 * time.Hour, "For 2h 0m from this time: SQL Server or its event session was stopped for all or a part of this time."},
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
				{"May be incomplete", nil, `Cannot read the files of the event session "netdata_deadlocks" (SQL Server error 25718).`},
			},
		},
		"a record that is no deadlock graph": {
			server: deadlockServer{
				health: runningSession(10*day, deadlockEvent{at: -time.Hour, text: "<event/>"}),
			},
			after: -day,
			want: []notice{
				{"May be incomplete", nil, "Netdata could not read 1 deadlock record."},
				{
					"No deadlocks",
					-time.Hour,
					"The selected timeframe has no deadlocks. This is the time of the latest one on record.",
				},
			},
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
					`For 1h 0m from this time: SQL Server cannot open the files of the event session "system_health" (error 25718). ` +
						"Its ring buffer has no older records.",
				},
			},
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
				{"Not recorded", -8 * time.Hour, "For 2h 0m from this time: SQL Server has no older records."},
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

func TestDeadlockInfo_ReadsHeartbeatsOncePerServerStart(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	router := newTestRouter(db)
	server := deadlockServer{
		health: eventSessionState{
			exists:  true,
			started: -time.Hour + time.Millisecond,
			files:   []time.Duration{-10 * time.Hour, -time.Hour},
		},
	}
	for at := -10 * time.Hour; at <= -time.Hour; at += time.Minute {
		server.heartbeats = append(server.heartbeats, at)
	}
	server.expect(mock, false)
	first := router.HandleRaw(t.Context(), deadlockRequest("", -5*time.Hour))
	server.heartbeats = nil
	server.health.started += 4 * time.Millisecond // SQL Server calculates it for each read
	server.expect(mock, false)
	second := router.HandleRaw(t.Context(), deadlockRequest("", -5*time.Hour))
	server.health.files[0] = -3 * time.Hour // SQL Server deleted the older file
	server.expect(mock, false)
	third := router.HandleRaw(t.Context(), deadlockRequest("", -5*time.Hour))

	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Empty(t, first.Data)
	assert.Empty(t, second.Data)
	assert.Equal(t, [][]any{
		{"Not recorded", "For 2h 0m from this time: SQL Server has no older records."},
	}, tableRows(t, third, "Deadlock", "Query"))
}

func TestDeadlockInfo_DoesNotRepeatFailedReadOfHeartbeats(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	router := newTestRouter(db)
	server := deadlockServer{
		health: eventSessionState{
			exists:  true,
			started: -time.Hour,
			files:   []time.Duration{-10 * time.Hour, -time.Hour},
		},
		heartbeatErr: context.DeadlineExceeded,
	}
	server.expect(mock, false)
	first := router.HandleRaw(t.Context(), deadlockRequest("", -5*time.Hour))
	server.heartbeatErr = nil
	for at := -10 * time.Hour; at <= -time.Hour; at += time.Minute {
		server.heartbeats = append(server.heartbeats, at) // nobody reads them
	}
	server.expect(mock, false)
	second := router.HandleRaw(t.Context(), deadlockRequest("", -5*time.Hour))

	want := [][]any{
		{"May be incomplete", `For 4h 0m from this time: Netdata cannot tell whether the event session "system_health" ran all the time.`},
	}
	assert.Equal(t, want, tableRows(t, first, "Deadlock", "Query"))
	assert.Equal(t, want, tableRows(t, second, "Deadlock", "Query"))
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

func TestDeadlockInfo_LimitsTheList(t *testing.T) {
	history := &deadlockHistory{
		patterns: make(map[string]*deadlockPattern),
		seen:     make(map[[32]byte]bool),
		limit:    10, // three deadlocks of two sessions
	}
	for minute := range 20 {
		at := time.Duration(-60+minute) * time.Minute
		text := strings.ReplaceAll(eventText(t, at, "procedures"), "7891", fmt.Sprint(8000+minute))
		history.add(deadlockTime(at).UTC().Format(eventTimeLayout), text, true)
	}
	history.trim()

	rows := history.deadlockRows()
	require.Len(t, rows, 1+3*3)
	assert.Equal(t, "More deadlocks", rows[0].name)
	assert.Contains(t, rows[0].notice, "17 deadlocks before this time")
	assert.True(t, rows[0].at.Equal(deadlockTime(-43*time.Minute)))
	assert.True(t, rows[1].at.Equal(deadlockTime(-41*time.Minute)))
	assert.Equal(t, 20, rows[1].repeats)
	patterns := history.patternRows()
	require.Len(t, patterns, 1)
	assert.Equal(t, 20, patterns[0].pattern.deadlocks)
}

func TestDeadlockInfo_JoinsShortGaps(t *testing.T) {
	var gaps []recordingGap
	for i := range 13 {
		from := deadlockTime(time.Duration(i) * time.Hour)
		gaps = append(gaps, recordingGap{
			timeRange: timeRange{from: from, to: from.Add(time.Duration(13-i) * time.Minute)},
		})
	}

	limited := limitGaps(gaps)

	require.Len(t, limited, recordingGapLimit+1)
	assert.True(t, limited[0].from.Equal(deadlockTime(0)))
	assert.Equal(t, "There are 3 shorter times like these, 6m0s in total.", limited[recordingGapLimit].text)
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
			server:  failed(eventSessionState{err: denied}),
			status:  403,
			message: "GRANT VIEW SERVER PERFORMANCE STATE",
		},
		"no permission for the files": {
			server:  failed(eventSessionState{exists: true, filesErr: denied}),
			status:  403,
			message: "GRANT VIEW SERVER PERFORMANCE STATE",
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
		timeframe []time.Duration
		from, to  string
	}{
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
			mock.ExpectQuery("FROM sys.databases").WillReturnRows(sqlmock.NewRows([]string{"id", "name"}))
			mock.ExpectQuery("sys.server_event_sessions").WithArgs("system_health", driver.Value("xml_deadlock_report")).
				WillReturnRows(sqlmock.NewRows(make([]string, 8)).AddRow(time.Now(), 0, "health", true, false, nil, nil, nil))
			mock.ExpectQuery("WHERE f.object_name").WithArgs("health_0_*.xel", test.from, test.to).
				WillReturnError(errors.New("done"))

			response := newTestRouter(db).HandleRaw(t.Context(), deadlockRequest("", test.timeframe...))

			assert.Equal(t, 500, response.Status)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}
