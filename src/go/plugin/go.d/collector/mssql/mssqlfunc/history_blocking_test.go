// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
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
			RootBlocker:     sessionhistory.RootBlockerSelf,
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
		// last seen in seconds from the start, samples, application, source.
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
				"Session 52: 60 4 20 9, 20-30, 2 of 12 samples, app-52, samples",
				"Session 51: 30 1 30 25, 20-40, 3 of 12 samples, app-51, samples",
			},
		},
		// A block that one sample found is not 10 seconds long.
		"short waits in one sample and in two": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 4, time.Second), blocker(52, 2, 0)},
				},
				sample{
					at:       30,
					sessions: []sessionhistory.Session{blocker(53, 1, time.Second)},
				},
				sample{
					at:       60,
					sessions: []sessionhistory.Session{blocker(53, 1, 2*time.Second)},
				},
			),
			want: []string{
				"Session 53: 20 1 20 2, 30-60, 2 of 12 samples, app-53, samples",
				"Session 51: 8 4 2 1, 20-20, 1 of 12 samples, app-51, samples",
				"Session 52: 0 2 0 0, 20-20, 1 of 12 samples, app-52, samples",
			},
		},
		// The client gives up after 28 seconds and tries again, so one sample finds a new wait.
		"a client that tries again during a long block": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 1, 15*time.Second)},
				},
				sample{
					at:       30,
					sessions: []sessionhistory.Session{blocker(51, 1, 25*time.Second)},
				},
				sample{
					at:       40,
					sessions: []sessionhistory.Session{blocker(51, 1, 7*time.Second)},
				},
				sample{
					at:       50,
					sessions: []sessionhistory.Session{blocker(51, 1, 17*time.Second)},
				},
				sample{
					at:       90,
					sessions: []sessionhistory.Session{blocker(51, 1, 3*time.Second)},
				},
			),
			want: []string{"Session 51: 50 1 50 25, 20-90, 5 of 12 samples, app-51, samples"},
		},
		"a sample at the start of the timeframe stands for no time in it": {
			samples: covered(
				sample{
					at:       0,
					sessions: []sessionhistory.Session{blocker(51, 1, 25*time.Second), blocker(52, 9, 25*time.Second)},
				},
				sample{
					at:       10,
					sessions: []sessionhistory.Session{blocker(51, 2, time.Second)},
				},
			),
			want: []string{"Session 51: 4 2 2 1, 10-10, 1 of 12 samples, app-51, samples"},
		},
		"the timeframe starts between two samples": {
			samples: covered(
				sample{
					at:       -4,
					sessions: []sessionhistory.Session{blocker(51, 1, 25*time.Second)},
				},
				sample{
					at:       6,
					sessions: []sessionhistory.Session{blocker(51, 2, 35*time.Second)},
				},
			),
			want: []string{"Session 51: 12 2 6 35, 6-6, 1 of 13 samples, app-51, samples"},
		},
		"the timeframe ends after the sample": {
			samples: covered(sample{
				at:       118,
				sessions: []sessionhistory.Session{blocker(51, 3, 5*time.Second)},
			}),
			want: []string{"Session 51: 21 3 7 5, 118-118, 1 of 12 samples, app-51, samples"},
		},
		"a missed sample": {
			samples: covered(sample{
				at:       60,
				interval: 20,
				sessions: []sessionhistory.Session{blocker(51, 3, 25*time.Second)},
			}),
			want: []string{"Session 51: 60 3 20 25, 60-60, 1 of 11 samples, app-51, samples"},
		},
		"a session with two blocking requests": {
			samples: covered(sample{
				at: 60,
				sessions: []sessionhistory.Session{
					blocker(51, 2, 3*time.Second),
					blocker(51, 1, time.Second),
				},
			}),
			want: []string{"Session 51: 18 3 6 3, 60-60, 1 of 12 samples, app-51, samples"},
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
				"Session 51: 4 2 2 1, 20-20, 1 of 12 samples, app-51, samples",
				"Session 51: 2 1 2 1, 60-60, 1 of 12 samples, other, samples",
			},
		},
		"a restart of the server": {
			samples: covered(
				sample{
					at:       20,
					sessions: []sessionhistory.Session{blocker(51, 2, time.Second)},
				},
				sample{
					at:     60,
					server: "restarted",
					sessions: []sessionhistory.Session{
						blocker(51, 1, time.Second, func(s *sessionhistory.Session) { s.LoginTime = login.Add(time.Hour) }),
					},
				},
			),
			want: []string{
				"Session 51: 4 2 2 1, 20-20, 1 of 12 samples, app-51, samples",
				"Session 51: 2 1 2 1, 60-60, 1 of 12 samples, app-51, samples",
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
				"Orphaned distributed transactions: 40 3 20 4, 20-30, 2 of 12 samples, <nil>, samples",
				"Sessions that wait for each other: 6 1 6 3, 20-20, 1 of 12 samples, <nil>, samples",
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
						blocker(51, 1, 21*time.Second),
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
				"25% not recorded 20-90: Read all available lock wait reports without detecting loss (SQL Server reporting is best effort, estimated wait threshold 20s)",
				"Session 77: 80 3 40 35, 40-60, 2 of 7 samples, app-77, SQL Server reports",
				"Session 51: 30 1 30 21, 20-40, 2 of 7 samples, app-51, samples and SQL Server reports",
			},
		},
		"a report in a gap lost a blocker": {
			samples: []sample{
				{at: 20, interval: 20},
				{at: 120, interval: 20},
				{at: 40, reported: true, sessions: []sessionhistory.Session{
					blocker(51, 1, 21*time.Second), blocker(52, 1, 21*time.Second),
				}, lost: 1},
			},
			gaps: []sessionhistory.Gap{{
				From:    time.Unix(20, 0),
				To:      time.Unix(120, 0),
				Result:  sessionhistory.GapComplete,
				Samples: 1,
				MinWait: 20 * time.Second,
			}},
			want: []string{
				"58% not recorded 20-120: Some lock wait reports may be missing: some are no longer stored " +
					"(SQL Server reporting is best effort, estimated wait threshold 20s)",
				"Blockers missing 30-40: Some rows that name blockers are no longer stored",
				"Session 52: 10 1 10 21, 40-40, 1 of 3 samples, app-52, SQL Server reports",
			},
		},
		"a client tries again when the samples start again": {
			samples: slices.Concat(
				[]sample{
					{at: 10},
					{at: 20, sessions: []sessionhistory.Session{blocker(51, 1, 15*time.Second)}},
					{at: 40, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}},
					{at: 50, sessions: []sessionhistory.Session{blocker(51, 1, 11*time.Second)}},
					{at: 60, interval: 10}, {at: 80, interval: 20}, {at: 100, interval: 20}, {at: 120, interval: 20},
				},
				[]sample{
					{at: 30, reported: true, sessions: []sessionhistory.Session{
						blocker(51, 1, 25*time.Second),
					}},
				},
			),
			gaps: []sessionhistory.Gap{{From: time.Unix(20, 0), To: time.Unix(40, 0), Result: sessionhistory.GapOpen}},
			want: []string{
				"<1% not recorded 20-40: The lock waits that SQL Server reported for this time are not read yet",
				"Session 51: 40 1 40 25, 20-50, 4 of 9 samples, app-51, samples and SQL Server reports",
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
				"Blockers missing 10-20: Some rows that name blockers are no longer stored",
				"Session 52: 4 1 4 2, 20-20, 1 of 12 samples, app-52, samples",
			},
		},
		"late report overlaps the recovery sample": {
			samples: []sample{
				{at: 110, sessions: []sessionhistory.Session{blocker(51, 1, 36*time.Second)}},
				{at: 120},
				{at: 104, reported: true, sessions: []sessionhistory.Session{blocker(51, 1, 30*time.Second)}},
			},
			gaps: []sessionhistory.Gap{{From: time.Unix(0, 0), To: time.Unix(110, 0), Result: sessionhistory.GapOpen}},
			want: []string{
				"78% not recorded 0-110: The lock waits that SQL Server reported for this time are not read yet",
				"Session 51: 16 1 16 36, 104-110, 2 of 3 samples, app-51, samples and SQL Server reports",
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
				"Blockers missing 20-90: Some rows that name blockers are no longer stored; " +
					"Some rows that name blockers are no longer stored",
				"Session 51: 2 1 2 1, 20-20, 1 of 12 samples, app-51, samples",
			},
		},
		"lost blocker at the start of an outage": {
			samples: []sample{{at: 0, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}, lost: 1}},
			want: []string{
				"100% not recorded 0-120: Nothing is stored for this time",
				"Blockers missing 0-0: Some rows that name blockers are no longer stored",
			},
		},
		"lost blockers at the boundary and in the next sample": {
			samples: covered(
				sample{at: 0, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}, lost: 1},
				sample{at: 10, sessions: []sessionhistory.Session{blocker(51, 1, time.Second)}, lost: 1},
			),
			want: []string{"Blockers missing 0-10: Some rows that name blockers are no longer stored"},
		},
		"an outage that lasts": {
			samples:  []sample{{at: 10}, {at: 20}},
			failures: []sessionhistory.Failure{{Time: time.Unix(30, 0), Reason: "the connection to SQL Server failed"}},
			want:     []string{"83% not recorded 20-120: Sample failed: the connection to SQL Server failed"},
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
			for _, row := range rowsByColumn(t, response) {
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
				if id == unsampledRowID || id == missingBlockersRowID {
					assert.Nil(t, row["Total Wait"], "zero would say that nothing was blocked")
					assert.Nil(t, row["Seen In"])
					assert.Equal(t, map[string]any{"severity": "warning"}, row["rowOptions"])
					got = append(got, fmt.Sprintf(
						"%v %d-%d: %s",
						row["Blocker"],
						seen("First Seen"),
						seen("Last Seen"),
						strings.Join(gapReasons(row), "; "),
					))
					continue
				}
				got = append(got, fmt.Sprintf(
					"%v: %v %v %v %v, %d-%d, %v, %v, %v",
					row["Blocker"],
					seconds("Total Wait"),
					row["Most Blocked"],
					seconds("Blocking Time"),
					seconds("Longest Wait"),
					seen("First Seen"),
					seen("Last Seen"),
					row["Seen In"],
					row["Application"],
					row["Source"],
				))
			}
			assert.Equal(t, test.want, got)
		})
	}
}

// The link of every blocker opens the sessions that its line counts, and no others.
func TestBlockingHistory_IdleBlocker(t *testing.T) {
	const lastQuery = ". Query is its last one, which may not be the one that took the locks"
	idle := func(*sessionhistory.Session) {}
	runs := func(s *sessionhistory.Session) { s.Status = "suspended" }
	startNotKnown := func(s *sessionhistory.Session) { s.TransactionStart = time.Time{} }

	tests := map[string]struct {
		before, last func(*sessionhistory.Session) // changes a blocker that is idle in a transaction
		want         any
	}{
		"idle in the last sample": {
			before: runs,
			last:   idle,
			want:   "Idle when last seen, transaction open for 1h 0m" + lastQuery,
		},
		"runs a query in the last sample": {
			before: idle,
			last:   runs,
		},
		"the start of the transaction is not known": {
			before: startNotKnown,
			last:   startNotKnown,
			want:   "Idle when last seen, with an open transaction" + lastQuery,
		},
		"a lock of the session without a transaction": {
			before: idle,
			last:   func(s *sessionhistory.Session) { s.OpenTransactions, s.TransactionStart = 0, time.Time{} },
			want:   "Idle when last seen" + lastQuery,
		},
		"the text of the query is not known": {
			before: idle,
			last:   func(s *sessionhistory.Session) { s.Query = "" },
			want:   "Idle when last seen, transaction open for 1h 0m",
		},
		"recorded by an earlier version": {
			before: idle,
			last:   func(s *sessionhistory.Session) { s.RootBlocker = "" },
			want:   "Idle when last seen, transaction open for 1h 0m" + lastQuery + ". " + olderRowsNote,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newWaitsHistory(t)
			blocker := func(change func(*sessionhistory.Session)) sessionhistory.Session {
				s := rootBlocker(51, 1, time.Minute, "app")
				s.Status = "sleeping"
				s.OpenTransactions = 1
				s.TransactionStart = h.start.Add(20*time.Second - time.Hour)
				change(&s)
				return s
			}
			last := blocker(test.last)
			h.blockers(0, 10, sessionhistory.SourceAgent, blocker(test.before))
			h.blockers(10, 20, sessionhistory.SourceAgent, last)
			h.blockers(20, 30, sessionhistory.SourceAgent)
			rows := rowsByColumn(t, h.blocking(0, 30, nil))
			require.Len(t, rows, 1)
			assert.Equal(t, test.want, rows[0]["Note"])
			assert.Equal(t, optional(last.Query), rows[0]["Query"])
		})
	}
}

func TestBlockingHistory_BlockedSessionsLink(t *testing.T) {
	type sample struct {
		at   float64 // seconds from now
		rows []*sessionRow
	}
	// SQL Server stores login times in steps of about 3 milliseconds.
	firstLogin, secondLogin := time.Unix(1000, 0), time.Unix(1000, 3e6)
	client := func(row *sessionRow, change ...func(*sessionRow)) *sessionRow {
		row.session = &sessionInfo{
			loginTime:   firstLogin,
			application: "shop",
			host:        "web",
			login:       "shop",
		}
		row.transactionID = int64(row.sessionID) * 100               // as in the reports of waits
		row.transactionStart = firstLogin.Add(-7 * time.Millisecond) // often before the login, on real servers
		for _, f := range change {
			f(row)
		}
		return row
	}
	waiting := func(id, blocker int) *sessionRow {
		row := client(blockedRow(id, 0, blocker))
		row.blockers[0].wait.time = 20 * time.Second
		row.wait = row.blockers[0].wait
		return row
	}
	blocking := func(change ...func(*sessionRow)) *sessionRow { return client(idleRow(51), change...) }
	application := func(name string) func(*sessionRow) {
		return func(row *sessionRow) { row.session.application = name }
	}
	nextTransaction := func(row *sessionRow) { row.transactionID, row.transactionStart = 9, secondLogin }
	nextLogin := func(row *sessionRow) { row.session.loginTime = secondLogin }
	inTransaction := func(id int, report serverReport) serverReport {
		report.xml = strings.Replace(report.xml, `spid="51" clientapp="app51" xactid="5100"`,
			fmt.Sprintf(`spid="51" clientapp="app51" xactid="%d"`, id), 1)
		return report
	}

	tests := map[string]struct {
		samples []sample
		reports []serverReport // in a gap from -900 to -100
		delay   time.Duration  // of the clock of the server in the first sample after the gap
		older   bool           // an earlier version of Netdata stored the first sample
		// want has the line, when the blocker was first seen, and the sessions that the link opens.
		want []string
	}{
		"a connection pool uses the same connection again": {
			samples: []sample{
				{at: -950, rows: []*sessionRow{blocking(), waiting(61, 51), waiting(62, 61)}},
				{at: -940, rows: []*sessionRow{blocking(nextTransaction, nextLogin), waiting(63, 51)}},
			},
			want: []string{"Session 51 at -950: 61 62", "Session 51 at -940: 63"},
		},
		"a session blocks with several transactions": {
			samples: []sample{
				{at: -950, rows: []*sessionRow{blocking(), waiting(61, 51)}},
				{at: -940, rows: []*sessionRow{blocking(nextTransaction), waiting(62, 51)}},
			},
			want: []string{"Session 51 at -950: 61 62"},
		},
		// A .NET TransactionScope takes the connection from the pool for each command, and the transaction stays open.
		"a connection pool uses the connection again in the same transaction": {
			samples: []sample{
				{at: -950, rows: []*sessionRow{blocking(), waiting(61, 51)}},
				{at: -940},
				{at: -930, rows: []*sessionRow{blocking(nextLogin), waiting(62, 51)}},
				{at: -920, rows: []*sessionRow{blocking(nextTransaction, nextLogin), waiting(63, 51)}},
			},
			want: []string{"Session 51 at -950: 61 62", "Session 51 at -920: 63"},
		},
		// A step of a SQL Server Agent job has the ID of the job until the login can read its name.
		"the application gets another name": {
			samples: []sample{
				{at: -950, rows: []*sessionRow{blocking(application("Job 0xE1")), waiting(61, 51)}},
				{at: -940, rows: []*sessionRow{blocking(application("Archive")), waiting(62, 51)}},
			},
			want: []string{"Session 51 at -950: 61 62"},
		},
		"chains behind blockers that are not sessions": {
			samples: []sample{{at: -950, rows: []*sessionRow{
				waiting(61, -2), waiting(62, 61), waiting(63, 62),
				waiting(64, -3), waiting(65, 64), waiting(66, 65),
				waiting(67, -4), waiting(68, 67), waiting(69, 68),
				waiting(71, 99), waiting(72, 71), waiting(73, 72),
				waiting(74, 76), waiting(75, 74), waiting(76, 75),
			}}},
			want: []string{
				"Orphaned distributed transactions at -950: 61 62 63",
				"Deferred recovery transactions at -950: 64 65 66",
				"Latch owners in transition at -950: 67 68 69",
				"Unknown sessions at -950: 71 72 73",
				"Sessions that wait for each other at -950: 74 75 76",
			},
		},
		"a gap during the block": {
			samples: []sample{
				{at: -900, rows: []*sessionRow{blocking(), waiting(61, 51)}},
				{at: -100, rows: []*sessionRow{blocking(), waiting(64, 51)}},
			},
			reports: []serverReport{waits(-800, 62, 51, 12), waits(-800, 63, 62, 12)},
			want:    []string{"Session 51 at -900: 61 62 63 64"},
		},
		// The sampler keeps the first login time of a blocker, but not of a session that waits itself.
		"the blocker waits itself in the last sample before the gap": {
			samples: []sample{
				{at: -950, rows: []*sessionRow{blocking(), waiting(61, 51)}},
				{at: -900, rows: []*sessionRow{client(blockedRow(51, 0, 99), nextLogin), waiting(62, 51)}},
				{at: -100, rows: []*sessionRow{blocking(nextLogin), waiting(64, 51)}},
			},
			reports: []serverReport{waits(-800, 63, 51, 12)},
			want:    []string{"Session 51 at -950: 61 63 64", "Unknown sessions at -900: 51 62"},
		},
		"the first sample after the gap is slow": {
			samples: []sample{
				{at: -900, rows: []*sessionRow{blocking(), waiting(61, 51), waiting(62, 51)}},
				{at: -100},
			},
			reports: []serverReport{waits(-899, 63, 51, 12)},
			delay:   3 * time.Second,
			want:    []string{"Session 51 at -900: 61 62 63"},
		},
		"the block begins in the gap": {
			samples: []sample{
				{at: -900},
				{at: -100, rows: []*sessionRow{blocking(), waiting(62, 51)}},
				{at: -90, rows: []*sessionRow{blocking(nextTransaction, nextLogin), waiting(63, 51)}},
			},
			reports: []serverReport{waits(-800, 61, 51, 12)},
			want:    []string{"Session 51 at -800: 61 62", "Session 51 at -90: 63"},
		},
		"only reports": {
			samples: []sample{{at: -900}, {at: -100}},
			reports: []serverReport{
				waits(-800, 61, 51, 12), waits(-800, 62, 61, 12), inTransaction(7, waits(-600, 63, 51, 12)),
				waits(-500, 64, -2, 12), waits(-500, 65, 64, 12),
			},
			want: []string{
				"Session 51 at -800: 61 62",
				"Orphaned distributed transactions at -500: 64 65",
				"Session 51 at -600: 63",
			},
		},
		"an earlier version stored the first sample": {
			samples: []sample{
				{at: -950, rows: []*sessionRow{blocking(), waiting(61, 51)}},
				{at: -940, rows: []*sessionRow{blocking(), waiting(62, 51), waiting(63, -2)}},
			},
			older: true,
			want: []string{
				"Session 51 at -950: 62. Blocked Sessions leaves out what an earlier version of Netdata recorded",
				"Orphaned distributed transactions at -940: 63",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, server := time.Now(), defaultReportServer()
				store := sessionhistorytest.Run(t)
				recorder, err := store.Record(t.Context(), "prod", sessionhistory.DefaultPolicy())
				require.NoError(t, err)
				defer recorder.Release(t.Context())
				instance := sessionhistory.Server{
					Name:  server.name,
					Start: serverClock(start, server.restarted).Format(serverStartLayout),
				}
				var blockers knownBlockers
				for i, sample := range test.samples {
					tree, err := linkBlockingTree(t.Context(), sample.rows)
					require.NoError(t, err)
					blockers.keepLogins(instance, sample.rows, tree)
					sampled, heads := newSampledSessions(sample.rows, tree)
					sessions := make([]sessionhistory.Session, len(sampled))
					for j := range sampled {
						sessions[j] = sampled[j].session()
						if test.older && i == 0 {
							sessions[j].RootBlocker = ""
						}
					}
					require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
						ID:              strconv.Itoa(i),
						Source:          sessionhistory.SourceAgent,
						Server:          instance,
						Time:            agentClock(start, sample.at),
						ServerTime:      serverClock(start, sample.at),
						Interval:        10 * time.Second,
						Sessions:        len(sessions),
						BlockedSessions: countBlockedSessions(sample.rows),
						Heads:           heads,
					}, sessions))
				}
				if test.reports != nil {
					require.NoError(t, recorder.Flush(t.Context()))
					server.reports = test.reports
					gap := testGap(start, -900, -100)
					gap.ServerTo = gap.ServerTo.Add(test.delay)
					fills, _, err := server.fill(t, openReportGaps(gap), reportReadMaxBytes)
					require.NoError(t, err)
					tops := recorder.Heads(t.Context(), gap.From)
					require.NoError(t, IdentifyBlockers(fills, tops))
					for _, sample := range fills[0].Samples {
						require.NoError(t, recorder.AddSample(t.Context(), sample.Sample, sample.Sessions))
					}
					require.NoError(t, recorder.AddGap(t.Context(), fills[0].Gap))
				}

				handler := NewHistoryHandler(store).(funcapi.RawMethodHandler)
				call := func(method string, selections map[string]any) *funcapi.FunctionResponse {
					body, err := json.Marshal(map[string]any{
						"after":      start.Add(-1000 * time.Second).Unix(),
						"before":     start.Unix(),
						"selections": selections,
					})
					require.NoError(t, err)
					return handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
						Method:  method,
						Payload: body,
					})
				}
				selections := map[string]any{paramServer: []string{"prod"}}
				history := call(blockingHistoryMethodID, selections)
				require.Len(t, history.RowLinks, 1)
				link := history.RowLinks[0]
				assert.Equal(t, sessionHistoryFunction, link.Function)

				var got []string
				for _, row := range rowsByColumn(t, history) {
					followed := make(map[string]any)
					for _, s := range link.Selections {
						if s.Selection != "" {
							followed[s.Param] = selections[s.Selection]
						} else if value := row[s.Column]; value != nil {
							followed[s.Param] = []string{value.(string)}
						}
					}
					sessions, most := storedSessions(t, call(sessionHistoryMethodID, followed))
					if row["Row ID"] == unsampledRowID {
						assert.Empty(t, sessions)
						continue
					}
					assert.Equal(t, row["Most Blocked"], most)
					seen := time.UnixMilli(row["First Seen"].(int64)).Sub(start).Seconds()
					line := fmt.Sprintf("%v at %v: %s", row["Blocker"], seen, strings.Join(sessions, " "))
					if row["Note"] != nil {
						line += fmt.Sprintf(". %v", row["Note"])
					}
					got = append(got, line)
				}
				assert.ElementsMatch(t, test.want, got)
			})
		})
	}
}

// storedSessions returns the IDs of the sessions on a page of Session History, in ascending order, and the highest
// number of them in one sample.
func storedSessions(t *testing.T, response *funcapi.FunctionResponse) (ids []string, most int) {
	t.Helper()
	encoded, err := json.Marshal(response.RawResponse)
	require.NoError(t, err)
	var body struct {
		Status  int                       `json:"status"`
		Columns map[string]map[string]any `json:"columns"`
		Data    [][]any                   `json:"data"`
	}
	require.NoError(t, json.Unmarshal(encoded, &body))
	require.Equal(t, 200, body.Status)
	samples := make(map[any]int)
	for _, row := range body.Data {
		value := func(field string) any { return row[int(body.Columns[field]["index"].(float64))] }
		ids = append(ids, fmt.Sprint(value(sessionhistory.FieldSession)))
		sample := value(sessionhistory.FieldSampleID)
		samples[sample]++
		most = max(most, samples[sample])
	}
	slices.Sort(ids)
	return ids, most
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
				row.wait.time = time.Minute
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
			lines := readBlockerLines(t, &rec.Stream, at.Add(-10*time.Second), at)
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

func TestBlockerLines_OneSample(t *testing.T) {
	tests := map[string]struct {
		wait, interval time.Duration
		selected       time.Duration // the interval when zero
		after          time.Duration // from the sample to the end of the timeframe, a minute when zero
		login          time.Duration // before the sample, an hour when zero
		transaction    time.Duration // before the sample, none when zero
		head           sessionhistory.Head
		want           time.Duration
	}{
		"a wait is found on average halfway":          {wait: 2 * time.Second, want: 4 * time.Second},
		"no more than the interval":                   {wait: 7 * time.Second, want: 10 * time.Second},
		"a wait longer than the interval":             {wait: time.Minute, want: 10 * time.Second},
		"the interval of the sample counts":           {wait: 7 * time.Second, interval: 20 * time.Second, want: 14 * time.Second},
		"the timeframe starts during the wait":        {wait: 4 * time.Second, selected: time.Second, want: 5 * time.Second},
		"the timeframe ends soon after the sample":    {wait: 4 * time.Second, after: time.Second, want: 5 * time.Second},
		"the wait began before the blocker logged in": {wait: time.Minute, login: 2 * time.Second, want: 4 * time.Second},
		"the transaction is older than the pooled login": {
			wait:        time.Minute,
			login:       2 * time.Second,
			transaction: 3 * time.Second,
			want:        6 * time.Second,
		},
		"the transaction began after the login": {
			wait:        time.Minute,
			login:       3 * time.Second,
			transaction: time.Second,
			want:        6 * time.Second,
		},
		"a blocker that is not a session has no login": {
			wait:  4 * time.Second,
			login: time.Second,
			head:  sessionhistory.HeadCircle,
			want:  8 * time.Second,
		},
		"the clock of the server was set back": {wait: 2 * time.Second, login: -time.Hour, want: 4 * time.Second},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			at := time.Now()
			interval := cmp.Or(test.interval, 10*time.Second)
			row := sessionhistory.StoredSession{
				Sample: sessionhistory.Sample{
					ID:         "1",
					Time:       at.Add(time.Hour), // the Agent has another clock
					ServerTime: at,
					Interval:   interval,
				},
				Session: sessionhistory.Session{
					ID:                   51,
					LoginTime:            at.Add(-cmp.Or(test.login, time.Hour)),
					Head:                 cmp.Or(test.head, sessionhistory.HeadSession),
					BlockedSessions:      3,
					GroupBlockedSessions: 3,
					LongestWait:          test.wait,
				},
			}
			if test.transaction != 0 {
				row.TransactionStart = at.Add(-test.transaction)
			}
			blockers := make(blockerLines)
			blockers.add(&row, cmp.Or(test.selected, interval))

			lines := blockers.ranked(row.Time.Add(cmp.Or(test.after, time.Minute)), 6)
			require.Len(t, lines, 1)
			assert.Equal(t, test.want, lines[0].blockingTime)
			assert.Equal(t, 3*test.want, lines[0].blockedTime)
			assert.Equal(t, test.wait, lines[0].longestWait, "as measured")
		})
	}
}

// Rows with a block of one length must show this length on average, whenever the samples come.
func TestBlockerLines_AverageError(t *testing.T) {
	const interval = 10 * time.Second
	tests := map[string]struct {
		length, every time.Duration // every is zero for a single block
		blocks        int
		tolerance     float64
	}{
		"a tiny block":                  {length: 20 * time.Millisecond, blocks: 1, tolerance: 0.05},
		"a second":                      {length: time.Second, blocks: 1, tolerance: 0.05},
		"half an interval":              {length: 5 * time.Second, blocks: 1, tolerance: 0.05},
		"an interval, the worst length": {length: 10 * time.Second, blocks: 1, tolerance: 0.26},
		"two intervals":                 {length: 20 * time.Second, blocks: 1, tolerance: 0.05},
		"ten minutes":                   {length: 10 * time.Minute, blocks: 1, tolerance: 0.05},
		"a client that retries":         {length: time.Second, every: 1030 * time.Millisecond, blocks: 600, tolerance: 0.05},
		"a second every 7 seconds":      {length: time.Second, every: 7 * time.Second, blocks: 500, tolerance: 0.05},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			end := start.Add(time.Duration(test.blocks)*test.every + test.length + interval)
			var shown time.Duration
			rows := 0
			for shift := 2500 * time.Microsecond; shift < interval; shift += 5 * time.Millisecond {
				blockers := make(blockerLines)
				samples := 0
				for at := start.Add(shift); at.Before(end); at = at.Add(interval) {
					samples++
					age := at.Sub(start)
					if test.every != 0 {
						if age/test.every >= time.Duration(test.blocks) {
							continue
						}
						age %= test.every
					}
					if age >= test.length {
						continue
					}
					blockers.add(&sessionhistory.StoredSession{
						Sample: sessionhistory.Sample{
							ID:         strconv.Itoa(samples),
							Time:       at,
							ServerTime: at,
							Interval:   interval,
						},
						Session: sessionhistory.Session{
							ID:              51,
							LoginTime:       start.Add(-time.Hour),
							Head:            sessionhistory.HeadSession,
							BlockedSessions: 1,
							LongestWait:     age,
						},
					}, interval)
				}
				for _, line := range blockers.ranked(end, samples) {
					shown += line.blockedTime
					rows++
				}
			}
			require.Positive(t, rows)
			truth := float64(test.blocks) * test.length.Seconds()
			assert.InEpsilon(t, truth, shown.Seconds()/float64(rows), test.tolerance)
		})
	}
}

func TestBlockingHistory_Limit(t *testing.T) {
	start := time.Now().Add(-time.Hour)
	blockers := make(blockerLines)
	for i := range blockingHistoryLimit + 5 {
		blockers.add(&sessionhistory.StoredSession{
			Sample: sessionhistory.Sample{
				ID:       "1",
				Time:     start,
				Interval: 10 * time.Second,
			},
			Session: sessionhistory.Session{
				ID:              i + 51,
				LoginTime:       start,
				Head:            sessionhistory.HeadSession,
				BlockedSessions: i + 1,
				LongestWait:     time.Second,
			},
		}, time.Second)
	}
	ranked := blockers.ranked(start, 1)
	require.Len(t, ranked, blockingHistoryLimit)
	assert.Equal(t, blockingHistoryLimit+5, ranked[0].blockedSessions)
}

// readBlockerLines returns the rows of the view by blocker.
func readBlockerLines(t *testing.T, stream *sessionhistory.Stream, after, before time.Time) []*blockerLine {
	t.Helper()
	result, err := readBlockingHistory(t.Context(), stream, blockingRequest{
		view: blockersViews[0],
	}, after, before)
	require.NoError(t, err)
	return result.lines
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
				lines := readBlockerLines(t, &rec.Stream, start.Add(-501*time.Second), start.Add(-499*time.Second))
				first := slices.IndexFunc(lines, func(l *blockerLine) bool { return l.reported })
				require.Positive(t, first)
				require.Len(t, lines[first:], min(test.roots, 200))
				assert.Equal(t, unsampledRowID, lines[0].key)
				if test.limited {
					require.Equal(t, 2, first)
					assert.Equal(t, missingBlockersRowID, lines[1].key)
					assert.Contains(t, lines[1].note, "row limit")
					assert.NotContains(t, lines[0].note, "without detecting loss")
				} else {
					require.Equal(t, 1, first)
					assert.Contains(t, lines[0].note, "without detecting loss")
				}
				for _, line := range lines[first:] {
					require.Equal(t, time.Second, line.blockingTime)
					require.Equal(t, time.Second, line.blockedTime)
				}
			})
		})
	}
}
