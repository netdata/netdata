// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

func TestBlockingHistory(t *testing.T) {
	login := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	blocker := func(id, blocks int, wait time.Duration, change ...func(*sessionhistory.Session)) sessionhistory.Session {
		s := sessionhistory.Session{
			ID:              id,
			LoginTime:       login,
			Role:            sessionhistory.RoleRootBlocker,
			Head:            sessionhistory.HeadSession,
			Application:     fmt.Sprintf("app-%d", id),
			Query:           "UPDATE t",
			BlockedSessions: blocks,
			LongestWait:     wait,
			TransactionID:   int64(id) * 1000,
		}
		for _, f := range change {
			f(&s)
		}
		return s
	}
	unnamed := func(head sessionhistory.Head, blocked int) func(*sessionhistory.Session) {
		return func(s *sessionhistory.Session) { s.Head, s.GroupBlockedSessions = head, blocked }
	}
	type sample struct {
		at       int // seconds from the start of the timeframe
		interval int // seconds, 10 when zero
		server   string
		sessions []sessionhistory.Session
		reported bool
		lost     int // rows written earlier and no longer stored
	}
	covered := func(samples ...sample) []sample {
		for at := 10; at <= 120; at += 10 {
			if !slices.ContainsFunc(samples, func(s sample) bool {
				return at <= s.at && at > s.at-max(s.interval, 10)
			}) {
				samples = append(samples, sample{
					at: at,
				})
			}
		}
		slices.SortStableFunc(samples, func(a, b sample) int { return a.at - b.at })
		return samples
	}

	tests := map[string]struct {
		samples  []sample
		gaps     []sessionhistory.Gap
		failures []sessionhistory.Failure
		// want has blocker, blocked session time, blocked sessions, blocking time and longest wait in seconds, first and
		// last seen in seconds from the start, application, source.
		want []string
	}{
		"nothing blocked": {
			samples: covered(),
			want:    []string{},
		},
		"the most blocked session time first": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 1, 5*time.Second), blocker(52, 4, 9*time.Second)},
				},
				sample{
					at:       30,
					sessions: []sessionhistory.Session{blocker(51, 1, 15*time.Second), blocker(52, 2, 4*time.Second)},
				},
				sample{
					at:       40,
					sessions: []sessionhistory.Session{blocker(51, 1, 25*time.Second)},
				},
			),
			want: []string{
				"Session 52: 60 4 20 9, 20-30, app-52, samples",
				"Session 51: 30 1 30 25, 20-40, app-51, samples",
			},
		},
		"a missed sample": {
			samples: covered(sample{
				at:       60,
				interval: 20,
				sessions: []sessionhistory.Session{blocker(51, 3, time.Second)},
			}),
			want: []string{"Session 51: 60 3 20 1, 60-60, app-51, samples"},
		},
		"a session with two blocking requests": {
			samples: covered(sample{
				at: 60,
				sessions: []sessionhistory.Session{
					blocker(51, 1, time.Second),
					blocker(51, 2, 3*time.Second),
				},
			}),
			want: []string{"Session 51: 30 3 10 3, 60-60, app-51, samples"},
		},
		"the number of a session used again": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 2, time.Second)},
				},
				sample{
					at: 60,
					sessions: []sessionhistory.Session{blocker(51, 1, time.Second, func(s *sessionhistory.Session) {
						s.LoginTime, s.Application, s.TransactionID = login.Add(time.Hour), "other", 7
					})},
				},
			),
			want: []string{
				"Session 51: 20 2 10 1, 20-20, app-51, samples",
				"Session 51: 10 1 10 1, 60-60, other, samples",
			},
		},
		"a restart of the server": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 2, time.Second)},
				},
				sample{
					at:       60,
					server:   "restarted",
					sessions: []sessionhistory.Session{blocker(51, 1, time.Second)},
				},
			),
			want: []string{
				"Session 51: 20 2 10 1, 20-20, app-51, samples",
				"Session 51: 10 1 10 1, 60-60, app-51, samples",
			},
		},
		"blockers that are not sessions": {
			samples: covered(
				sample{
					at: 20,
					sessions: []sessionhistory.Session{
						blocker(61, 2, time.Second, unnamed(sessionhistory.HeadTransaction, 3)),
						blocker(62, 1, 2*time.Second, unnamed(sessionhistory.HeadTransaction, 3)),
						blocker(63, 1, 3*time.Second, unnamed(sessionhistory.HeadCircle, 1)),
					},
				},
				sample{
					at: 30,
					sessions: []sessionhistory.Session{
						blocker(61, 1, 4*time.Second, unnamed(sessionhistory.HeadTransaction, 1)),
					},
				},
			),
			want: []string{
				"Orphaned distributed transactions: 40 3 20 4, 20-30, <nil>, samples",
				"Sessions that wait for each other: 10 1 10 3, 20-20, <nil>, samples",
			},
		},
		"reports in a gap": {
			samples: slices.Concat(
				[]sample{
					{at: 10},
					{at: 20, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}},
				},
				[]sample{{at: 100}, {at: 110}, {at: 120}},
				[]sample{
					{at: 40, interval: 20, reported: true, sessions: []sessionhistory.Session{
						blocker(51, 1, 21*time.Second, func(s *sessionhistory.Session) { s.LoginTime = time.Time{} }),
						blocker(77, 1, 15*time.Second, func(s *sessionhistory.Session) { s.LoginTime = time.Time{} }),
					}},
					{at: 60, interval: 20, reported: true, sessions: []sessionhistory.Session{
						blocker(77, 3, 35*time.Second, func(s *sessionhistory.Session) { s.LoginTime = time.Time{} }),
					}},
				},
			),
			gaps: []sessionhistory.Gap{
				{From: time.Unix(20, 0), To: time.Unix(90, 0), Result: sessionhistory.GapOpen},
				{
					From:    time.Unix(20, 0),
					To:      time.Unix(90, 0),
					Result:  sessionhistory.GapComplete,
					Samples: 2,
					MinWait: 20 * time.Second,
				},
			},
			want: []string{
				"Not recorded 20-90: Read all available lock wait reports without detecting loss (SQL Server reporting is best effort, estimated wait threshold 20s)",
				"Session 77: 80 3 40 35, 40-60, app-77, SQL Server reports",
				"Session 51: 30 1 30 21, 20-40, app-51, samples and SQL Server reports",
			},
		},
		"one of two roots survived retention": {
			samples: covered(sample{
				at: 20,
				sessions: []sessionhistory.Session{
					blocker(51, 1, time.Second), blocker(52, 1, 2*time.Second),
				},
				lost: 1,
			}),
			want: []string{
				"Not recorded 10-20: Some rows that name blockers are no longer stored",
				"Session 52: 10 1 10 2, 20-20, app-52, samples",
			},
		},
		"late report overlaps the recovery sample": {
			samples: []sample{
				{at: 110, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}},
				{at: 120},
				{at: 104, reported: true, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}},
			},
			gaps: []sessionhistory.Gap{{From: time.Unix(0, 0), To: time.Unix(110, 0), Result: sessionhistory.GapOpen}},
			want: []string{
				"Not recorded 0-110: The lock waits that SQL Server reported for this time are not read yet",
				"Session 51: 16 1 16 1, 104-110, app-51, samples and SQL Server reports",
			},
		},
		"samples that lost their sessions": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 1, time.Second)},
				},
				sample{
					at:       30,
					sessions: []sessionhistory.Session{blocker(51, 1, time.Second)},
					lost:     1,
				},
				sample{
					at:       40,
					sessions: []sessionhistory.Session{blocker(51, 1, time.Second)},
					lost:     1,
				},
				sample{
					at:       90,
					sessions: []sessionhistory.Session{blocker(51, 1, time.Second)},
					lost:     1,
				},
			),
			want: []string{
				"Not recorded 20-40: Some rows that name blockers are no longer stored",
				"Not recorded 80-90: Some rows that name blockers are no longer stored",
				"Session 51: 10 1 10 1, 20-20, app-51, samples",
			},
		},
		"lost blocker at the start of an outage": {
			samples: []sample{{at: 0, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}, lost: 1}},
			want: []string{
				"Not recorded 0-120: Nothing is stored for this time",
				"Not recorded 0-0: Some rows that name blockers are no longer stored",
			},
		},
		"lost blockers at the boundary and in the next sample": {
			samples: covered(
				sample{at: 0, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}, lost: 1},
				sample{at: 10, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}, lost: 1},
			),
			want: []string{"Not recorded 0-10: Some rows that name blockers are no longer stored"},
		},
		"an outage that lasts": {
			samples:  []sample{{at: 10}, {at: 20}},
			failures: []sessionhistory.Failure{{Time: time.Unix(30, 0), Reason: "the connection to SQL Server failed"}},
			want:     []string{"Not recorded 20-120: Sample failed: the connection to SQL Server failed"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			store := sessionhistorytest.Run(t)
			recorder, err := store.Record(t.Context(), "prod", sessionhistory.DefaultPolicy())
			require.NoError(t, err)
			start := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
			at := func(offset time.Time) time.Time { return start.Add(time.Duration(offset.Unix()) * time.Second) }
			for i, s := range test.samples {
				id, source := strconv.Itoa(i), sessionhistory.SourceAgent
				if s.reported {
					gap := sessionhistory.Gap{
						From: at(test.gaps[0].From),
					}
					id, source = gap.SampleIDPrefix()+id, sessionhistory.SourceReport
				}
				var blocked int
				for _, session := range s.sessions {
					blocked += session.BlockedSessions
				}
				interval := 10
				if s.interval != 0 {
					interval = s.interval
				}
				sampledAt := start.Add(time.Duration(s.at) * time.Second)
				require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
					ID:         id,
					Source:     source,
					Time:       sampledAt,
					ServerTime: sampledAt,
					Interval:   time.Duration(interval) * time.Second,
					Server: sessionhistory.Server{
						Name:  "sql",
						Start: s.server,
					},
					BlockedSessions: blocked,
					Sessions:        len(s.sessions),
					Heads:           len(s.sessions),
					StoredSessions:  s.lost,
				}, s.sessions[s.lost:]))
			}
			for _, failure := range test.failures {
				failure.Time = at(failure.Time)
				require.NoError(t, recorder.AddFailure(t.Context(), failure))
			}
			for _, gap := range test.gaps {
				gap.From, gap.To, gap.Time = at(gap.From), at(gap.To), time.Now()
				gap.ServerFrom, gap.ServerTo = gap.From, gap.To
				require.NoError(t, recorder.AddGap(t.Context(), gap))
			}

			response := callBlockingHistory(t, store, map[string]any{
				"after":      start.Unix(),
				"before":     start.Unix() + 120,
				"selections": map[string]any{"server": []string{"prod"}},
			})
			require.Equal(t, 200, response.Status, response.Message)
			got := make([]string, 0)
			ids := make(map[string]bool)
			for _, row := range blockingHistoryRows(t, response) {
				id := row["Row ID"].(string)
				assert.NotContains(t, ids, id, "the table needs a unique key for each row")
				ids[id] = true
				seconds := func(column string) any {
					if row[column] == nil {
						return "?"
					}
					return row[column].(int64) / 1000
				}
				seen := func(column string) int64 { return row[column].(int64)/1000 - start.Unix() }
				if row["Blocker"] == "Not recorded" {
					assert.Nil(t, row["Blocked Session Time"], "zero would say that nothing was blocked")
					assert.Equal(t, map[string]any{"severity": "warning"}, row["rowOptions"])
					got = append(
						got,
						fmt.Sprintf("Not recorded %d-%d: %v", seen("First Seen"), seen("Last Seen"), row["Note"]),
					)
					continue
				}
				got = append(got, fmt.Sprintf(
					"%v: %v %v %v %v, %d-%d, %v, %v",
					row["Blocker"],
					seconds("Blocked Session Time"),
					row["Blocked Sessions"],
					seconds("Blocking Time"),
					seconds("Longest Wait"),
					seen("First Seen"),
					seen("Last Seen"),
					row["Application"],
					row["Source"],
				))
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestBlockingHistory_MultipleRequestsInUnnamedGroup(t *testing.T) {
	for name, test := range map[string]struct {
		rows []*sessionRow
		want int
	}{
		"two requests at the top": {
			rows: []*sessionRow{blockedRow(51, 1, -2), blockedRow(51, 2, -2)},
			want: 1,
		},
		"one waiter below two different heads": {
			rows: []*sessionRow{blockedRow(51, 0, -2), blockedRow(52, 0, -2), blockedRow(60, 1, 51), blockedRow(60, 2, 52)},
			want: 3,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			for _, row := range test.rows {
				row.session = &sessionInfo{}
			}
			tree, err := linkBlockingTree(ctx, test.rows)
			require.NoError(t, err)
			sampled, heads := newSampledSessions(test.rows, tree)
			require.Equal(t, 2, heads)
			rows := make([]sessionhistory.Session, len(sampled))
			for i := range sampled {
				rows[i] = sampled[i].session()
			}
			rec, err := sessionhistorytest.Run(t).Record(ctx, "local", sessionhistory.DefaultPolicy())
			require.NoError(t, err)
			defer rec.Release(t.Context())
			at := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
			require.NoError(t, rec.AddSample(ctx, sessionhistory.Sample{
				ID: "mars", Source: sessionhistory.SourceAgent, Time: at, ServerTime: at,
				Interval: 10 * time.Second, Sessions: len(rows), Heads: heads, BlockedSessions: countBlockedSessions(test.rows),
			}, rows))
			lines, err := readBlockerLines(ctx, &rec.Stream, at.Add(-10*time.Second), at)
			require.NoError(t, err)
			require.Len(t, lines, 1)
			assert.Equal(t, test.want, lines[0].blockedSessions)
			assert.Equal(t, time.Duration(test.want)*10*time.Second, lines[0].blockedTime)
		})
	}
}

func TestBlockingHistory_GroupCountBeforeLimit(t *testing.T) {
	// Each tree has one immediate waiter. Only the first 200 rows fit.
	var rows []*sessionRow
	for i := range maxSampleSessions + 1 {
		row := blockedRow(1000+i, 0, -2)
		row.session = &sessionInfo{}
		rows = append(rows, row)
	}
	tree, err := linkBlockingTree(t.Context(), rows)
	require.NoError(t, err)
	sampled, heads := newSampledSessions(rows, tree)
	require.Equal(t, len(rows), heads)
	for _, s := range sampled[:maxSampleSessions] {
		row := s.session()
		require.Equal(t, 1, row.BlockedSessions)
		require.Equal(t, len(rows), row.GroupBlockedSessions)
	}
}

func TestBlockingHistory_Limits(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	var parts []sessionhistory.Unsampled
	for i := range 30 {
		from := start.Add(time.Duration(i) * time.Minute)
		parts = append(parts, sessionhistory.Unsampled{
			From: from,
			To:   from.Add(time.Duration(10+i) * time.Second),
			Text: "down",
		})
	}
	lines := unsampledLines(parts)
	require.Len(t, lines, blockingHistoryGapLimit+1)
	assert.True(
		t,
		slices.IsSortedFunc(
			lines[:blockingHistoryGapLimit],
			func(a, b *blockerLine) int { return a.first.Compare(b.first) },
		),
	)
	assert.Equal(t, parts[20].From, lines[0].first, "the longest ones have a line of their own")
	rest := lines[blockingHistoryGapLimit]
	assert.Equal(t, parts[0].From, rest.first)
	assert.Equal(t, parts[19].To, rest.last)
	assert.Equal(t, "20 shorter times without samples, 6m30s in total", rest.note)
	parts[0].MissingHeads = true
	assert.Contains(t, unsampledLines(parts)[blockingHistoryGapLimit].note, "Some blockers are missing")

	blockers := &blockerLines{
		lines:         make(map[string]*blockerLine),
		byTransaction: make(map[string]*blockerLine),
	}
	for i := range blockingHistoryLimit + 5 {
		blockers.add(&sessionhistory.StoredSession{
			Sample: sessionhistory.Sample{
				ID:   "1",
				Time: start,
			},
			Session: sessionhistory.Session{
				ID:              i + 51,
				LoginTime:       start,
				Head:            sessionhistory.HeadSession,
				BlockedSessions: i + 1,
			},
		}, time.Second)
	}
	ranked := blockers.ranked()
	require.Len(t, ranked, blockingHistoryLimit)
	assert.Equal(t, blockingHistoryLimit+5, ranked[0].blockedSessions)
}

func TestHistoryServerSelection(t *testing.T) {
	store := sessionhistorytest.Run(t)
	handler := NewHistoryHandler(store).(funcapi.RawMethodHandler)
	for _, method := range HistoryMethods(store.Available) {
		response := handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method: method.ID,
			Info:   true,
		})
		assert.Equal(t, 503, response.Status, "%s without any history", method.ID)
		assert.Contains(t, response.Message, "functions.session_history.enabled")
	}

	now := time.Now()
	for _, job := range []string{"prod", "dev"} {
		recorder, err := store.Record(t.Context(), job, sessionhistory.DefaultPolicy())
		require.NoError(t, err)
		require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
			ID:              job,
			Source:          sessionhistory.SourceAgent,
			Time:            now.Add(-time.Minute),
			ServerTime:      now.Add(-time.Minute),
			Sessions:        2,
			Interval:        10 * time.Second,
			BlockedSessions: 1,
			Heads:           1,
		}, []sessionhistory.Session{{
			ID:              51,
			LoginTime:       now,
			Head:            sessionhistory.HeadSession,
			Role:            sessionhistory.RoleRootBlocker,
			Application:     "app of " + job,
			BlockedSessions: 1,
		}}))
	}
	for _, method := range HistoryMethods(store.Available) {
		t.Run(method.ID, func(t *testing.T) {
			applications := func(req funcapi.RawMethodRequest) (int, string) {
				req.Method = method.ID
				response := handler.HandleRaw(t.Context(), req)
				body := response.RawResponse
				status := response.Status
				if body != nil {
					encoded, err := json.Marshal(body)
					require.NoError(t, err)
					return body["status"].(int), string(encoded)
				}
				encoded, err := json.Marshal([]any{response.Data, response.Message})
				require.NoError(t, err)
				return status, string(encoded)
			}
			for name, test := range map[string]struct {
				req        funcapi.RawMethodRequest
				wantStatus int
				want       string
				wantNot    string
			}{
				"a selection": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"after":-600,"before":0,"selections":{"server":["prod"]}}`),
					},
					wantStatus: 200,
					want:       "app of prod",
					wantNot:    "app of dev",
				},
				"an argument": {
					req: funcapi.RawMethodRequest{
						Args:    []string{"server:prod"},
						Payload: []byte(`{"after":-600}`),
					},
					wantStatus: 200,
					want:       "app of prod",
					wantNot:    "app of dev",
				},
				"no selection yet": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"after":-600,"before":0,"selections":{}}`),
					},
					wantStatus: 200,
					want:       "app of dev",
					wantNot:    "app of prod",
				},
				"no payload": {
					wantStatus: 200,
					want:       "app of dev",
					wantNot:    "app of prod",
				},
				"a job without history": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"selections":{"server":["gone"]}}`),
					},
					wantStatus: 404,
					want:       "gone",
				},
				"two selections": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"selections":{"server":["dev","prod"]}}`),
					},
					wantStatus: 400,
					want:       "one string value",
				},
			} {
				status, body := applications(test.req)
				assert.Equal(t, test.wantStatus, status, name)
				assert.Contains(t, body, test.want, name)
				if test.wantNot != "" {
					assert.NotContains(t, body, test.wantNot, name)
				}
			}
		})
	}
}

func callBlockingHistory(t *testing.T, store *sessionhistory.Store, payload map[string]any) *funcapi.FunctionResponse {
	t.Helper()
	body, err := json.Marshal(payload)
	require.NoError(t, err)
	return NewHistoryHandler(store).(funcapi.RawMethodHandler).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method:  blockingHistoryMethodID,
		Payload: body,
	})
}

func blockingHistoryRows(t *testing.T, response *funcapi.FunctionResponse) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for _, values := range response.Data.([][]any) {
		row := make(map[string]any)
		require.Len(t, values, len(response.Columns))
		for name, column := range response.Columns {
			row[name] = values[column.(map[string]any)["index"].(int)]
		}
		rows = append(rows, row)
	}
	return rows
}

func TestBlockingHistory_ReportWindow(t *testing.T) {
	for name, test := range map[string]struct {
		roots, threshold int
		limited          bool
	}{
		"clip a long report to the selection": {roots: 1, threshold: 60},
		"the row limit kept every root":       {roots: 150, threshold: 10},
		"the row limit left out a whole tree": {roots: 201, threshold: 10, limited: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				server := defaultReportServer()
				server.threshold = test.threshold
				for i := range test.roots {
					server.reports = append(server.reports, waits(-500, 1000+i, 100+i, 2*test.threshold+5))
				}
				gap := testGap(start, -1000, -100)
				gap.Threshold = threshold(test.threshold)
				fills, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
				require.NoError(t, err)
				require.Len(t, fills, 1)
				fill := fills[0]
				store := sessionhistorytest.Run(t)
				rec, err := store.Record(t.Context(), "local", sessionhistory.DefaultPolicy())
				require.NoError(t, err)
				defer rec.Release(t.Context())
				for _, s := range fill.Samples {
					require.NoError(t, rec.AddSample(t.Context(), s.Sample, s.Sessions))
				}
				require.NoError(t, rec.AddGap(t.Context(), fill.Gap))
				lines, err := readBlockerLines(
					t.Context(),
					&rec.Stream,
					start.Add(-501*time.Second),
					start.Add(-499*time.Second),
				)
				require.NoError(t, err)
				require.Len(t, lines, min(test.roots, 200)+1)
				if test.limited {
					assert.Contains(t, lines[0].note, "row limit")
					assert.NotContains(t, lines[0].note, "without detecting loss")
				} else {
					assert.Contains(t, lines[0].note, "without detecting loss")
				}
				for _, line := range lines[1:] {
					require.Equal(t, time.Second, line.blockingTime)
					require.Equal(t, time.Second, line.blockedTime)
				}
			})
		})
	}
}
