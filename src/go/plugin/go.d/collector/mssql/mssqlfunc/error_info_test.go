// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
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

// errorServer is what SQL Server answers. Times are relative to the request.
type errorServer struct {
	directHealth                   bool
	configured, health             eventSessionState
	configuredEvents, healthEvents []string // in the files, in the order of the answer
	configuredRing, healthRing     string   // empty when the event session has no ring buffer
	actions                        []string // nil: all that Netdata asks for
}

var errorActions = []string{
	"client_app_name", "server_principal_name", "client_hostname", "database_name", "sql_text", "query_hash",
}

func errorEvent(at time.Duration, number, severity int, message string, actions ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `<event name="error_reported" package="sqlserver" timestamp="%s">`+
		`<data name="error_number"><value>%d</value></data><data name="severity"><value>%d</value></data>`+
		`<data name="state"><value>7</value></data><data name="category"><value>2</value><text>SERVER</text></data>`+
		`<data name="message"><value>`, deadlockTime(at).UTC().Format(eventTimeLayout), number, severity)
	_ = xml.EscapeText(&b, []byte(message))
	b.WriteString(`</value></data>`)
	for i := 0; i < len(actions); i += 2 {
		fmt.Fprintf(&b, `<action name="%s" package="sqlserver"><value>%s</value></action>`, actions[i], actions[i+1])
	}
	b.WriteString(`</event>`)
	return b.String()
}

func (s errorServer) expect(mock sqlmock.Sqlmock, useRingBuffer bool) {
	if s.directHealth {
		s.expectSource(mock, healthSessionName, s.health, s.healthEvents, s.healthRing, useRingBuffer)
		return
	}
	if s.expectSource(mock, "netdata_errors", s.configured, s.configuredEvents, s.configuredRing, useRingBuffer) {
		actions := s.actions
		if actions == nil {
			actions = errorActions
		}
		rows := sqlmock.NewRows([]string{"name"})
		for _, action := range actions {
			rows.AddRow(action)
		}
		mock.ExpectQuery("sys.server_event_session_actions").WithArgs("netdata_errors").WillReturnRows(rows)
		return
	}
	if s.configured.err == nil && s.configured.oldestErr == nil {
		s.expectSource(mock, healthSessionName, s.health, s.healthEvents, s.healthRing, useRingBuffer)
	}
}

// expectSource reports whether the event session has something to read.
func (s errorServer) expectSource(
	mock sqlmock.Sqlmock,
	name string,
	session eventSessionState,
	events []string,
	ring string,
	useRingBuffer bool,
) bool {
	session.expectSession(mock, name, errorEventName)
	if !session.exists || session.err != nil || session.noEvent {
		return false
	}
	if !useRingBuffer && !session.noFile {
		query := mock.ExpectQuery("sys.fn_xe_file_target_read_file").WithArgs(
			2*errorListLimit+1, "/log/"+name+"_0_*.xel", sqlmock.AnyArg(), sqlmock.AnyArg(), sqlmock.AnyArg())
		if session.filesErr == nil {
			rows := sqlmock.NewRows([]string{"file_name", "event_data"})
			for _, event := range events {
				rows.AddRow(deadlockFileName(name, session.files[len(session.files)-1]), event)
			}
			query.WillReturnRows(rows)
			oldest := mock.ExpectQuery("SELECT TOP \\(1\\) file_name").WithArgs("/log/"+name+"_0_*.xel", sqlmock.AnyArg())
			if session.oldestErr != nil {
				oldest.WillReturnError(session.oldestErr)
				return !errors.Is(session.oldestErr, context.DeadlineExceeded)
			}
			oldest.WillReturnRows(
				sqlmock.NewRows([]string{"file_name"}).AddRow(deadlockFileName(name, session.files[0])))
			return true
		}
		query.WillReturnError(session.filesErr)
	}
	if !useRingBuffer && name != healthSessionName {
		return false
	}
	rows := sqlmock.NewRows([]string{"target_data"})
	if ring != "" {
		rows.AddRow(ring)
	}
	mock.ExpectQuery("t.target_name = N'ring_buffer'").WithArgs(name).WillReturnRows(rows)
	return ring != ""
}

func (s errorServer) request(
	t *testing.T,
	useRingBuffer bool,
	timeframe ...time.Duration,
) *funcapi.FunctionResponse {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion: 16,
	}
	router.cfg.ErrorInfo.UseRingBuffer = useRingBuffer
	if s.directHealth {
		router.cfg.ErrorInfo.SessionName = "SYSTEM_HEALTH"
	}
	s.expect(mock, useRingBuffer)
	req := deadlockRequest("", timeframe...)
	req.Method = errorInfoMethodID
	response := router.HandleRaw(t.Context(), req)
	assert.NoError(t, mock.ExpectationsWereMet())
	return response
}

func TestErrorInfo_ListsErrors(t *testing.T) {
	server := errorServer{
		configured: runningSession(10 * time.Hour),
		configuredEvents: []string{
			errorEvent(
				-10*time.Minute,
				547,
				16,
				"The INSERT statement conflicted",
				"client_app_name",
				"shop-web",
				"server_principal_name",
				"shop",
				"client_hostname",
				"web01",
				"database_name",
				"shop",
				"sql_text",
				"INSERT dbo.orders &#x1;VALUES (1)",
				"query_hash",
				"13087066542645627366",
			),
			errorEvent(-20*time.Minute, 833, 10, "SQL Server has encountered 1 occurrence(s) of I/O requests",
				"client_app_name", "", "query_hash", "0"),
		},
	}

	response := server.request(t, false, -time.Hour)

	assert.Equal(
		t,
		[][]any{
			{
				deadlockTime(-10 * time.Minute).UnixMilli(), 547, 16, "The INSERT statement conflicted",
				"shop-web", "shop", "web01", "shop", "INSERT dbo.orders  VALUES (1)", 7, "0xB59E99AEAA4AC9E6",
			},
			{
				deadlockTime(
					-20 * time.Minute,
				).UnixMilli(),
				833, 10, "SQL Server has encountered 1 occurrence(s) of I/O requests",
				nil, nil, nil, nil, nil, 7, nil,
			},
		},
		tableRows(
			t,
			response,
			"Time",
			"Error",
			"Severity",
			"Message",
			"Application",
			"Login",
			"Host",
			"Database",
			"Query",
			"State",
			"Query Hash",
		),
	)
	assert.Empty(t, response.DefaultSortColumn, "a sort by time would move the notices")
	for name, group := range response.GroupBy {
		assert.Equal(t, []string{name}, group.Columns)
		assert.Contains(t, response.Columns, name)
	}
}

func TestErrorInfo_DiskWarnings(t *testing.T) {
	server := errorServer{
		configured: runningSession(time.Hour),
		configuredRing: `<RingBufferTarget truncated="0" totalEventsProcessed="3" eventCount="3">` +
			errorEvent(-3*time.Minute, 825, 10, "read retried") +
			errorEvent(-2*time.Minute, 50000, 10, "information") +
			errorEvent(-time.Minute, 833, 10, "slow disk") +
			"</RingBufferTarget>",
	}
	rows := tableRows(t, server.request(t, true, -time.Hour), "Error", "Severity")
	assert.Equal(t, [][]any{{833, 10}, {825, 10}}, rows)
}

func TestErrorInfo_FailedLogins(t *testing.T) {
	const client = "Login failed for user 'shop'."
	const reason = client + " Reason: Password did not match that for the login provided. [CLIENT: 192.0.2.1]"
	login := func(at time.Duration, message string) string {
		return errorEvent(at, errorNumberLoginFailed, 14, message)
	}
	tests := map[string]struct {
		events []string
		want   []any
	}{
		"both reports of one attempt": {
			events: []string{login(-time.Minute, client), login(-time.Minute, reason)},
			want:   []any{reason},
		},
		"two attempts at the same time": {
			events: []string{
				login(-time.Minute, client), login(-time.Minute, client),
				login(-time.Minute, reason), login(-time.Minute, reason),
			},
			want: []any{reason, reason},
		},
		"SQL Server does not write the reasons": {
			events: []string{login(-time.Minute, client), login(-time.Minute, client)},
			want:   []any{client, client},
		},
		"attempts of different logins": {
			events: []string{login(-time.Minute, reason), login(-time.Minute, "Login failed for user 'report'.")},
			want:   []any{reason, "Login failed for user 'report'."},
		},
		"unpaired reports from different clients": {
			events: []string{
				errorEvent(-time.Minute, 18456, 14, client, "client_hostname", "app01"),
				errorEvent(-time.Minute, 18456, 14, reason, "client_hostname", "app02"),
			},
			want: []any{client, reason},
		},
		"attempts at different times": {
			events: []string{login(-time.Minute, client), login(-3*time.Minute, reason)},
			want:   []any{client, reason},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			server := errorServer{
				configured:       runningSession(10 * time.Hour),
				configuredEvents: tc.events,
			}
			var got []any
			for _, row := range tableRows(t, server.request(t, false, -time.Hour), "Message") {
				got = append(got, row[0])
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestErrorInfo_InterleavedFailedLogins(t *testing.T) {
	const client = "Login failed for user 'shop'."
	var events []string
	var want [][]any
	for i, ip := range []string{"192.0.2.1", "192.0.2.10", "192.0.2.100"} {
		at := -time.Minute - time.Duration(i)*700*time.Millisecond
		reason := client + " Reason: Password did not match. [CLIENT: " + ip + "]"
		events = append(events,
			errorEvent(at, 18456, 14, reason),
			errorEvent(at-time.Millisecond, 18456, 14, client))
		want = append(want, []any{deadlockTime(at).UnixMilli(), reason})
	}
	server := errorServer{
		configured:       runningSession(time.Hour),
		configuredEvents: events,
	}
	assert.Equal(t, want, tableRows(t, server.request(t, false, -time.Hour), "Time", "Message"))

	slices.Reverse(events)
	server.configuredRing = `<RingBufferTarget truncated="0" totalEventsProcessed="6" eventCount="6">` +
		strings.Join(events, "") + "</RingBufferTarget>"
	assert.Equal(t, want, tableRows(t, server.request(t, true, -time.Hour), "Time", "Message"))
}

func TestErrorInfo_FailedLoginSplitByTimeframe(t *testing.T) {
	const before = -time.Minute
	const client = "Login failed for user 'shop'."
	const reason = client + " Reason: Password did not match."
	for name, tc := range map[string]struct {
		hostA, hostB string
	}{
		"distinct clients":              {"web01", "web02"},
		"session without client fields": {},
	} {
		t.Run(name, func(t *testing.T) {
			// Only the newer attempt's short message is inside the window.
			at := before - time.Millisecond
			earlier := before - 600*time.Millisecond
			events := []string{
				errorEvent(at, 18456, 14, client, "client_hostname", tc.hostA),
				errorEvent(earlier+time.Millisecond, 18456, 14, reason, "client_hostname", tc.hostB),
				errorEvent(earlier, 18456, 14, client, "client_hostname", tc.hostB),
			}
			server := errorServer{
				configured:       runningSession(time.Hour),
				configuredEvents: events,
				configuredRing: `<RingBufferTarget truncated="0" totalEventsProcessed="4" eventCount="4">` +
					strings.Join(events, "") + errorEvent(before, 18456, 14, reason, "client_hostname", tc.hostA) +
					"</RingBufferTarget>",
			}
			for _, ring := range []bool{false, true} {
				rows := tableRows(t, server.request(t, ring, -time.Hour, before), "Time", "Message")
				assert.Equal(t, [][]any{
					{deadlockTime(at).UnixMilli(), client},
					{deadlockTime(earlier + time.Millisecond).UnixMilli(), reason},
				}, rows)
			}
		})
	}
}

func TestErrorInfo_MoreErrorsThanTheListHolds(t *testing.T) {
	server := errorServer{
		configured: runningSession(10 * time.Hour),
	}
	for i := range errorListLimit + 1 {
		server.configuredEvents = append(
			server.configuredEvents,
			errorEvent(-time.Duration(i)*time.Second, 208, 16, fmt.Sprintf("error %d", i)),
		)
	}

	rows := tableRows(t, server.request(t, false, -time.Hour), "Time", "Message")

	require.Len(t, rows, 1+errorListLimit)
	oldest := rows[errorListLimit]
	assert.Equal(t, fmt.Sprintf("error %d", errorListLimit-1), oldest[1])
	assert.Equal(t, oldest[0].(int64)+1000, rows[0][0])
	assert.Contains(t, rows[0][1], "More errors. The list shows the newest 1000 errors.")
}

func TestErrorInfo_ContinueAtWholeSecond(t *testing.T) {
	const second = -time.Minute
	for name, tc := range map[string]struct {
		newer  time.Duration
		before time.Duration
		want   string
	}{
		"overlap recovers the omitted error": {-time.Second, second + time.Second, "overlap"},
		"one second fills the list":          {second + 900*time.Millisecond, second, "one second"},
	} {
		t.Run(name, func(t *testing.T) {
			events := make([]string, 0, errorListLimit+1)
			for range errorListLimit - 1 {
				events = append(events, errorEvent(tc.newer, 208, 16, "newer"))
			}
			events = append(events,
				errorEvent(second+200*time.Millisecond, 208, 16, "last shown"),
				errorEvent(second+100*time.Millisecond, 208, 16, "omitted"))
			const ring = `<RingBufferTarget truncated="0" totalEventsProcessed="%d" eventCount="%d">%s</RingBufferTarget>`
			server := errorServer{
				configured:     runningSession(10 * time.Hour),
				configuredRing: fmt.Sprintf(ring, len(events), len(events), strings.Join(events, "")),
			}
			rows := tableRows(t, server.request(t, true, -time.Hour), "Time", "Message")
			require.Len(t, rows, errorListLimit+1)
			assert.Equal(t, deadlockTime(tc.before).UnixMilli(), rows[0][0])
			assert.Contains(t, rows[0][1], tc.want)
			before := time.UnixMilli(rows[0][0].(int64)).Sub(deadlockTestNow)
			next := tableRows(t, server.request(t, true, -time.Hour, before), "Message")
			if tc.before == second {
				assert.Empty(t, next)
			} else {
				assert.Equal(t, [][]any{{"last shown"}, {"omitted"}}, next)
			}
		})
	}
}

// SQL Server records each failed login twice. The list must not get shorter for that.
func TestErrorInfo_FailedLoginsLeaveRoomForOtherErrors(t *testing.T) {
	tests := map[string]struct {
		logins, others int
		wantMore       bool
	}{
		"all errors fit": {
			logins: errorListLimit - 200,
			others: 200,
		},
		"more errors than the list holds": {
			logins:   errorListLimit,
			others:   1,
			wantMore: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			server := errorServer{
				configured: runningSession(10 * time.Hour),
			}
			for i := range tc.logins {
				at, login := -time.Duration(i)*time.Second, fmt.Sprintf("Login failed for user 'user%d'.", i)
				server.configuredEvents = append(
					server.configuredEvents,
					errorEvent(at, errorNumberLoginFailed, 14, login),
					errorEvent(at, errorNumberLoginFailed, 14, login+" Reason: Could not find a login."),
				)
			}
			for range tc.others {
				server.configuredEvents = append(server.configuredEvents, errorEvent(-30*time.Minute, 208, 16, "other"))
			}

			rows := tableRows(t, server.request(t, false, -time.Hour), "Message")

			if tc.wantMore {
				assert.Contains(t, rows[0][0], "More errors.")
				rows = rows[1:]
			}
			assert.Len(t, rows, errorListLimit)
			assert.Contains(t, rows[0][0], "Reason:")
		})
	}
}

func TestErrorInfo_Notices(t *testing.T) {
	const health = " This result comes from system_health, which records only errors of severity 20 and higher and a few others."
	const day = 24 * time.Hour
	ring := func(attributes string, events ...string) string {
		return "<RingBufferTarget " + attributes + ">" + strings.Join(events, "") + "</RingBufferTarget>"
	}
	oldError := errorEvent(-30*time.Minute, 208, 16, "old")
	newError := errorEvent(-10*time.Minute, 208, 16, "new")
	info := strings.Replace(
		errorEvent(-9*time.Minute, 5701, 0, "Changed database context"),
		"error_reported",
		"other",
		1,
	)

	tests := map[string]struct {
		server        errorServer
		useRingBuffer bool
		after         time.Duration
		want          []any
	}{
		"nothing to say": {
			server: errorServer{
				configured:       runningSession(day),
				configuredEvents: []string{newError},
			},
			after: -time.Hour,
			want:  []any{"new"},
		},
		"the event session has only the query": {
			server: errorServer{
				configured:       runningSession(day),
				configuredEvents: []string{newError},
				actions:          []string{"sql_text", "query_hash"},
			},
			after: -time.Hour,
			want: []any{
				"This event session does not record application, login, host and database. Run the upgrade command on " +
					"the integration page.",
				"new",
			},
		},
		"the event session does not record one value": {
			server: errorServer{
				configured: runningSession(day),
				actions:    []string{"client_app_name", "server_principal_name", "client_hostname", "database_name"},
			},
			after: -time.Hour,
			want:  []any{"This event session does not record query. Run the upgrade command on the integration page."},
		},
		"system_health selected directly and no records": {
			server: errorServer{
				directHealth: true,
				health:       runningSession(day),
			},
			after: -time.Hour,
			want:  []any{strings.TrimSpace(health)},
		},
		"system_health ring selected directly": {
			server: errorServer{
				directHealth: true,
				health:       runningSession(day),
				healthRing:   ring(`truncated="0" totalEventsProcessed="1" eventCount="1"`, newError),
			},
			useRingBuffer: true,
			after:         -time.Hour,
			want:          []any{strings.TrimSpace(health), "new"},
		},
		"there is no event session for errors": {
			server: errorServer{
				health:       runningSession(day),
				healthEvents: []string{newError},
			},
			after: -time.Hour,
			want:  []any{"The event session netdata_errors was not found." + health, "new"},
		},
		"the event session records something else": {
			server: errorServer{
				configured: eventSessionState{
					exists:  true,
					noEvent: true,
					files:   []time.Duration{-day},
				},
				health: runningSession(day),
			},
			after: -time.Hour,
			want:  []any{"The event session netdata_errors does not record errors." + health},
		},
		"the event session writes no file": {
			server: errorServer{
				configured: eventSessionState{
					exists:  true,
					started: -day,
					noFile:  true,
				},
				health: runningSession(day),
			},
			after: -time.Hour,
			want:  []any{"The event session netdata_errors writes no event file." + health},
		},
		"SQL Server cannot open the files": {
			server: errorServer{
				configured: eventSessionState{
					exists:  true,
					started: -day,
					files:   []time.Duration{-day},
					filesErr: mssqlDriver.Error{
						Number: 25718,
					},
				},
				health: runningSession(day),
			},
			after: -time.Hour,
			want: []any{
				"SQL Server could not read the files of the event session netdata_errors (SQL Server error 25718)." + health,
			},
		},
		"the files of system_health are out of reach too": {
			server: errorServer{
				health: eventSessionState{
					exists:  true,
					started: -day,
					files:   []time.Duration{-day},
					filesErr: mssqlDriver.Error{
						Number: 25718,
					},
				},
				healthRing: ring(`truncated="0" totalEventsProcessed="900" eventCount="2"`, newError, info),
			},
			after: -time.Hour,
			want: []any{
				"The event session netdata_errors was not found." + health,
				"Not recorded. For 50m0s from this time: SQL Server could not read the files of the event session " +
					"system_health (SQL Server error 25718). The ring buffer of SQL Server has no older records.",
				"new",
			},
		},
		"the ring buffer lost older events": {
			server: errorServer{
				configured: runningSession(day),
				configuredRing: ring(
					`truncated="0" totalEventsProcessed="900" eventCount="3"`,
					oldError,
					newError,
					info,
				),
			},
			useRingBuffer: true,
			after:         -time.Hour,
			want: []any{
				"Not recorded. For 30m0s from this time: The ring buffer of SQL Server has no older records.",
				"new",
				"old",
			},
		},
		"the ring buffer has everything since the start": {
			server: errorServer{
				configured:     runningSession(day),
				configuredRing: ring(`truncated="0" totalEventsProcessed="2" eventCount="2"`, oldError, newError),
			},
			useRingBuffer: true,
			after:         -20 * time.Minute,
			want:          []any{"new"},
		},
		"the event session has no ring buffer": {
			server: errorServer{
				configured: runningSession(day),
				health:     runningSession(day),
				healthRing: ring(`truncated="0" totalEventsProcessed="0" eventCount="0"`),
			},
			useRingBuffer: true,
			after:         -time.Hour,
			want: []any{
				"The event session netdata_errors does not run, or it has no ring buffer." + health,
			},
		},
		"the event session is younger than the timeframe": {
			server: errorServer{
				configured: runningSession(2 * time.Hour),
			},
			after: -5 * time.Hour,
			want:  []any{"Not recorded. For 3h 0m from this time: No older records were available to Netdata."},
		},
		"SQL Server lost events": {
			server: errorServer{
				configured: eventSessionState{
					exists:  true,
					started: -day,
					files:   []time.Duration{-day},
					dropped: 3,
				},
			},
			after: -time.Hour,
			want: []any{
				`May be incomplete. For 1h 0m from this time: SQL Server dropped events or buffers from "netdata_errors". ` +
					"Errors may be missing.",
			},
		},
		"SQL Server cannot read the oldest file": {
			server: errorServer{
				configured: eventSessionState{
					exists:  true,
					started: -day,
					files:   []time.Duration{-day},
					oldestErr: mssqlDriver.Error{
						Number: 25718,
					},
				},
				configuredEvents: []string{newError},
			},
			after: -time.Hour,
			want: []any{
				`May be incomplete. For 1h 0m from this time: The start of the retained history of "netdata_errors" is unknown.`,
				"new",
			},
		},
		"the filter of the integration page": {
			server: errorServer{
				configured: eventSessionState{
					exists:   true,
					started:  -day,
					files:    []time.Duration{-day},
					filtered: true,
				},
			},
			after: -time.Hour,
		},
		"an event that is no XML": {
			server: errorServer{
				configured:       runningSession(day),
				configuredEvents: []string{newError, "<event"},
			},
			after: -time.Hour,
			want:  []any{"May be incomplete. Netdata could not read 1 error record.", "new"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			response := tc.server.request(t, tc.useRingBuffer, tc.after)
			var got []any
			for _, row := range tableRows(t, response, "Message") {
				got = append(got, row[0])
			}
			assert.Equal(t, tc.want, got)
			assert.Equal(t, len(got) == 0, response.Message != "")
		})
	}
}

func TestErrorInfo_Failures(t *testing.T) {
	tests := map[string]struct {
		server     errorServer
		wantStatus int
		want       string
	}{
		"no event session": {
			wantStatus: 503,
			want: "error-info not enabled: The event session netdata_errors was not found. " +
				"The event session system_health was not found.",
		},
		"timeout": {
			server: errorServer{
				configured: eventSessionState{
					err: context.DeadlineExceeded,
				},
			},
			wantStatus: 504,
			want:       "functions.error_info.timeout",
		},
		"cancellation": {
			server: errorServer{
				health: eventSessionState{
					err: context.Canceled,
				},
			},
			wantStatus: 499,
			want:       "canceled",
		},
		"timeout after the errors are read": {
			server: errorServer{
				configured: eventSessionState{
					exists:    true,
					started:   -time.Hour,
					files:     []time.Duration{-time.Hour},
					oldestErr: context.DeadlineExceeded,
				},
			},
			wantStatus: 504,
			want:       "functions.error_info.timeout",
		},
		"permission": {
			server: errorServer{
				health: eventSessionState{
					err: mssqlDriver.Error{
						Number:  300,
						Message: "VIEW SERVER PERFORMANCE STATE permission was denied",
					},
				},
			},
			wantStatus: 403,
			want:       "GRANT VIEW SERVER PERFORMANCE STATE",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			response := tc.server.request(t, false, -time.Hour)
			assert.Equal(t, tc.wantStatus, response.Status)
			assert.Contains(t, response.Message, tc.want)
		})
	}
}

func TestErrorInfo_AzureSQLDatabase(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer db.Close()
	mock.ExpectQuery("FROM sys.database_event_sessions AS ses").WithArgs("netdata_errors", errorEventName).
		WillReturnRows(sqlmock.NewRows(make([]string, 9)))
	router := newTestRouter(db)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}

	response := router.HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: errorInfoMethodID,
	})

	assert.Equal(t, 503, response.Status, "Azure SQL Database has no system_health")
	assert.Equal(t, "error-info not enabled: The event session netdata_errors was not found.", response.Message)
	assert.NoError(t, mock.ExpectationsWereMet())

	for _, query := range []string{queryErrorEventActions, queryRingBuffer, ServerInfo{
		AzureSQLDatabase: true,
	}.sessionQueries().eventSession} {
		query = ServerInfo{
			AzureSQLDatabase: true,
		}.eventSessionSQL(query)
		assert.NotContains(t, query, "sys.server_event_session")
		assert.NotContains(t, query, "sys.dm_xe_session")
		assert.NotContains(t, query, "sys.dm_os_sys_info")
	}
}

func TestIsPermissionError_MissingServerState(t *testing.T) {
	err := mssqlDriver.Error{
		Number:  297,
		Message: "VIEW SERVER STATE permission was denied",
	}
	assert.True(t, isPermissionError(err))
}

func TestFunctionPermissionMessagesMatchEngineAndVersion(t *testing.T) {
	tests := map[string]struct {
		majorVersion  int
		engineEdition int
		want          string
	}{
		"SQL Server 2022": {
			majorVersion:  16,
			engineEdition: 3,
			want:          "VIEW SERVER PERFORMANCE STATE",
		},
		"SQL Server 2019": {
			majorVersion:  15,
			engineEdition: 3,
			want:          "VIEW SERVER STATE",
		},
		"Azure SQL Database": {
			majorVersion:  12,
			engineEdition: engineEditionAzureSQLDatabase,
			want:          "VIEW DATABASE PERFORMANCE STATE",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			router := newTestRouter(nil)
			router.deps.(*testDeps).info = ServerInfo{
				MajorVersion:     tc.majorVersion,
				AzureSQLDatabase: tc.engineEdition == engineEditionAzureSQLDatabase,
			}
			assert.Contains(t, router.cfg.errorInfoPermissionMessage(router.deps.ServerInfo()), tc.want)
			assert.Contains(t, router.deps.ServerInfo().deadlockPermissionMessage(), tc.want)
			assert.Contains(t, router.topQueriesPermissionMessage(), tc.want)
		})
	}
}

func TestErrorInfoPermissionMessage_AzureSQLDatabaseRingBuffer(t *testing.T) {
	router := newTestRouter(nil)
	router.deps.(*testDeps).info = ServerInfo{
		MajorVersion:     12,
		AzureSQLDatabase: true,
	}
	router.cfg.ErrorInfo.UseRingBuffer = true

	assert.Contains(t, router.cfg.errorInfoPermissionMessage(router.deps.ServerInfo()), "VIEW DATABASE STATE")
}
