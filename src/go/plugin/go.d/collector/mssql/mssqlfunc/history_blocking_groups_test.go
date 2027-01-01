// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// blocking requests Blocking History for the timeframe between two seconds after start.
func (h *waitsHistory) blocking(from, to int, selections map[string]string) *funcapi.FunctionResponse {
	h.t.Helper()
	return h.callMethod(blockingHistoryMethodID, from, to, selections)
}

// blockers adds a sample that has only the blockers.
func (h *waitsHistory) blockers(from, to int, source string, heads ...sessionhistory.Session) {
	h.t.Helper()
	blocked := 0
	for _, head := range heads {
		blocked += head.BlockedSessions
	}
	at := h.start.Add(time.Duration(to) * time.Second)
	require.NoError(h.t, h.recorder.AddSample(h.t.Context(), sessionhistory.Sample{
		ID:              fmt.Sprintf("%s-%d", source, to),
		Source:          source,
		Time:            at,
		ServerTime:      at,
		Interval:        time.Duration(to-from) * time.Second,
		Sessions:        len(heads) + blocked,
		BlockedSessions: blocked,
		Heads:           len(heads),
	}, heads))
}

// rootBlocker returns a session that blocks others since it logged in, long ago.
func rootBlocker(id, blocks int, wait time.Duration, application string) sessionhistory.Session {
	return sessionhistory.Session{
		ID:              id,
		LoginTime:       time.Unix(int64(id), 0),
		Role:            sessionhistory.RoleRootBlocker,
		Head:            sessionhistory.HeadSession,
		RootBlocker:     sessionhistory.RootBlockerSelf,
		Application:     application,
		Host:            "web-1",
		Login:           "shop",
		Query:           "UPDATE " + application,
		BlockedSessions: blocks,
		LongestWait:     wait,
	}
}

// waitingFor returns a session at the top of a tree whose blocker is not a session. All trees of its kind have this
// number of waiting sessions together.
func waitingFor(head sessionhistory.Head, id, blocks, all int, wait time.Duration) sessionhistory.Session {
	s := rootBlocker(id, blocks, wait, "waiting")
	s.Role, s.Head, s.RootBlocker, s.GroupBlockedSessions = sessionhistory.RoleBlocked, head, string(head), all
	return s
}

func TestBlockingHistory_ByApplication(t *testing.T) {
	const second = 1000
	h := newWaitsHistory(t)
	// 0-20 has no samples.
	h.blockers(20, 30, sessionhistory.SourceAgent,
		rootBlocker(51, 3, 20*time.Millisecond, "Reports"),
		rootBlocker(52, 2, 20*time.Millisecond, "Reports"),
		rootBlocker(60, 1, time.Minute, "Billing"),
		waitingFor(sessionhistory.HeadCircle, 70, 2, 4, time.Second),
		waitingFor(sessionhistory.HeadCircle, 71, 3, 4, 2*time.Second),
	)
	h.blockers(30, 40, sessionhistory.SourceAgent, rootBlocker(53, 1, 40*time.Millisecond, "Reports"))
	h.blockers(40, 50, sessionhistory.SourceAgent, rootBlocker(60, 1, 80*time.Second, "Billing"))
	h.blockers(50, 60, sessionhistory.SourceAgent, rootBlocker(61, 1, 10*time.Millisecond, ""))

	response := h.blocking(0, 60, map[string]string{paramBlockingView: "application"})
	require.NoError(t, funcapi.ValidateTimeChart(response.TimeChart))
	columns := []string{
		"Blocking Application", "Total Wait", "Share", "Blockers", "Most Blocked", "Longest Wait", "Main Query", "Seen In",
	}
	assert.Equal(t, [][]any{
		{"33% not recorded", nil, nil, nil, nil, nil, nil, nil},
		{"Reports", int64(60 * second), 60 / 1.3, 3, 5, int64(40), "UPDATE Reports", "2 of 4 samples"},
		{
			"Sessions that wait for each other",
			int64(40 * second),
			40 / 1.3,
			nil,
			4,
			int64(2 * second),
			nil,
			"1 of 4 samples",
		},
		{"Billing", int64(20 * second), 20 / 1.3, 1, 1, int64(80 * second), "UPDATE Billing", "2 of 4 samples"},
		{"[not known]", int64(10 * second), 10 / 1.3, 1, 1, int64(10), "UPDATE ", "1 of 4 samples"},
	}, tableRows(t, response, columns...))
	assert.Equal(t, time.Minute, response.TimeChart.BarWidth)
	assert.Equal(t, []funcapi.TimeChartSeries{
		{ID: "=Reports", Name: "Reports", Values: []float64{60.0 / 40}},
		{ID: "circle", Name: "Sessions that wait for each other", Values: []float64{40.0 / 40}},
		{ID: "=Billing", Name: "Billing", Values: []float64{20.0 / 40}},
		{ID: "=", Name: "[not known]", Values: []float64{10.0 / 40}},
	}, response.TimeChart.Series)

	assert.Nil(t, h.blocking(0, 60, nil).TimeChart, "the view by blocker has none")
}

func TestBlockingHistory_MainQueryCausedMostWaiting(t *testing.T) {
	h := newWaitsHistory(t)
	often, most := rootBlocker(51, 1, time.Second, "app"), rootBlocker(52, 5, time.Second, "app")
	often.Query, most.Query = "EXEC a_report", "UPDATE stock"
	h.blockers(0, 10, sessionhistory.SourceAgent, often)
	h.blockers(10, 20, sessionhistory.SourceAgent, often)
	h.blockers(20, 30, sessionhistory.SourceAgent, often, most)
	rows := tableRows(t, h.blocking(0, 30, map[string]string{paramBlockingView: "application"}), "Main Query")
	assert.Equal(t, [][]any{{"UPDATE stock"}}, rows)
}

// Reports are read after the samples of the Agent, also when they are older.
func TestBlockingHistory_FirstSeenInReport(t *testing.T) {
	h := newWaitsHistory(t)
	blocker := rootBlocker(51, 1, time.Second, "app")
	h.blockers(0, 10, sessionhistory.SourceReport, blocker)
	h.blockers(20, 30, sessionhistory.SourceAgent, blocker)
	h.blockers(30, 40, sessionhistory.SourceAgent)
	rows := rowsByColumn(t, h.blocking(0, 40, map[string]string{paramBlockingView: "application"}))
	row := rows[len(rows)-1]
	assert.Equal(t, h.start.Add(10*time.Second).UnixMilli(), row["First Seen"])
	assert.Equal(t, h.start.Add(30*time.Second).UnixMilli(), row["Last Seen"])
	assert.Equal(t, int64(20*1000), row["Total Wait"])
}

// TestBlockingHistory_GroupsMatchCount compares the tables and charts with a count of each single second.
func TestBlockingHistory_GroupsMatchCount(t *testing.T) {
	type sample struct {
		from, to int
		heads    []sessionhistory.Session
	}
	random := rand.New(rand.NewPCG(5, 6))
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	pool := make([]sessionhistory.Session, 60)
	for i := range pool {
		pool[i] = rootBlocker(51+i, 0, 0, pick("Checkout", "Checkout", "Reports", "", "[other]", "all", "circle"))
		pool[i].Host, pool[i].Login = pick("web-1", "web-2", ""), pick("shop", "report")
	}

	h := newWaitsHistory(t)
	var samples []sample
	for at := 0; at < 1200; {
		if at > 0 && random.IntN(8) == 0 {
			at += 15 + random.IntN(90) // no samples
		}
		s := sample{
			from: max(0, at-random.IntN(4)), // some overlap
			to:   at + 8 + random.IntN(5),
		}
		at = s.to
		for _, i := range random.Perm(len(pool))[:random.IntN(12)] {
			head := pool[i]
			head.BlockedSessions, head.LongestWait = 1+random.IntN(
				5,
			), time.Duration(
				random.IntN(20000),
			)*time.Millisecond
			s.heads = append(s.heads, head)
		}
		for i, kind := range []sessionhistory.Head{sessionhistory.HeadCircle, sessionhistory.HeadUnknown} {
			all := 2 + random.IntN(6)
			for n := range random.IntN(3) {
				s.heads = append(s.heads, waitingFor(kind, 500+10*i+n, 1+random.IntN(2), all, time.Second))
			}
		}
		random.Shuffle(len(s.heads), func(i, j int) { s.heads[i], s.heads[j] = s.heads[j], s.heads[i] })
		samples = append(samples, s)
		source := sessionhistory.SourceAgent
		if random.IntN(4) == 0 {
			source = sessionhistory.SourceReport
		}
		h.blockers(s.from, s.to, source, s.heads...)
	}

	// Both ends are inside a sample.
	from, to := samples[1].from+5, samples[len(samples)-2].to-3
	const width = 60
	bars := (to-1)/width - from/width + 1
	require.Zero(t, from/width)
	groupIDs := map[string]func(sessionhistory.Session) string{
		"application": func(s sessionhistory.Session) string { return "=" + s.Application },
		"host":        func(s sessionhistory.Session) string { return "=" + s.Host },
		"login":       func(s sessionhistory.Session) string { return "=" + s.Login },
	}
	require.Len(t, groupIDs, len(blockersViews)-1)
	type group struct {
		waited                   int // seconds of all sessions
		byBar                    []int
		blocking                 int // seconds
		most, samples            int
		blockers                 map[int]bool
		longest                  time.Duration
		first, last, lastCounted int
	}
	for _, filter := range []string{"", "all", "=Checkout", "=", "=all", "=circle", "circle", "none"} {
		for view, valueID := range groupIDs {
			t.Run(view+" "+cmp.Or(filter, "unset"), func(t *testing.T) {
				recorded := make([]int, bars)
				want := make(map[string]*group)
				for second := from; second < to; second++ {
					i := slices.IndexFunc(samples, func(s sample) bool { return s.to > second })
					// The first sample after the end is not read.
					if samples[i].from > second || samples[i].to > to {
						continue
					}
					bar := second / width
					recorded[bar]++
					blocked := make(map[string]int)
					for _, head := range samples[i].heads {
						application, id := "="+head.Application, valueID(head)
						if head.Head != sessionhistory.HeadSession {
							application, id = string(head.Head), string(head.Head)
						}
						if filter != "" && filter != "all" && filter != application {
							continue
						}
						g := want[id]
						if g == nil {
							g = &group{
								byBar:       make([]int, bars),
								blockers:    make(map[int]bool),
								first:       samples[i].to,
								lastCounted: -1,
							}
							want[id] = g
						}
						if head.Head == sessionhistory.HeadSession {
							blocked[id] += head.BlockedSessions
						} else {
							blocked[id] = head.GroupBlockedSessions
						}
						g.blockers[head.ID] = true
						g.longest = max(g.longest, head.LongestWait)
						g.last = samples[i].to
					}
					for id, n := range blocked {
						g := want[id]
						g.waited += n
						g.byBar[bar] += n
						g.blocking++
						g.most = max(g.most, n)
						if g.lastCounted != i {
							g.lastCounted = i
							g.samples++
						}
					}
				}

				selections := map[string]string{paramBlockingView: view}
				if filter != "" {
					selections[paramBlockingApplication] = filter
				}
				response := h.blocking(from, to, selections)
				total, share := 0, 0.0
				for _, g := range want {
					total += g.waited
				}
				var ranked []string
				for _, row := range rowsByColumn(t, response) {
					id := row["Row ID"].(string)
					if row["Total Wait"] == nil {
						assert.NotNil(t, row["Note"], "a row without time says why")
						continue
					}
					ranked = append(ranked, id)
					g := want[id]
					require.NotNil(t, g, id)
					seconds := func(at int) int64 { return h.start.Add(time.Duration(at) * time.Second).UnixMilli() }
					assert.Equal(t, int64(g.waited)*1000, row["Total Wait"], id)
					assert.InDelta(t, 100*float64(g.waited)/float64(total), row["Share"], 1e-9, id)
					assert.Equal(t, int64(g.blocking)*1000, row["Blocking Time"], id)
					assert.Equal(t, g.most, row["Most Blocked"], id)
					assert.Equal(t, g.longest.Milliseconds(), row["Longest Wait"], id)
					assert.Equal(t, seconds(g.first), row["First Seen"], id)
					assert.Equal(t, seconds(g.last), row["Last Seen"], id)
					assert.True(t, strings.HasPrefix(row["Seen In"].(string), strconv.Itoa(g.samples)+" of "), id)
					if strings.HasPrefix(id, "=") {
						assert.Equal(t, len(g.blockers), row["Blockers"], id)
					} else {
						assert.Nil(t, row["Blockers"], id)
					}
					share += row["Share"].(float64)
				}
				assert.ElementsMatch(t, slices.Collect(maps.Keys(want)), ranked)
				assert.True(t, slices.IsSortedFunc(ranked, func(a, b string) int {
					return cmp.Compare(want[b].waited, want[a].waited)
				}))
				if len(want) > 0 {
					assert.InDelta(t, 100, share, 1e-6)
				}

				chart := response.TimeChart
				require.NoError(t, funcapi.ValidateTimeChart(chart))
				assert.Equal(t, bars, chart.Bars)
				require.Len(t, chart.Series, len(want))
				for _, series := range chart.Series {
					for bar, value := range series.Values {
						if recorded[bar] == 0 {
							assert.True(t, math.IsNaN(value), "%s, bar %d without samples", series.Name, bar)
							continue
						}
						assert.InDelta(t, float64(want[series.ID].byBar[bar])/float64(recorded[bar]), value, 1e-9,
							"%s, bar %d", series.Name, bar)
					}
				}
			})
		}
	}
}

// TestBlockingHistory_GroupLinks follows the links of all rows. A link opens the sessions and the blockers that its row
// is about, and no others. When Session History cannot select them, it opens none.
func TestBlockingHistory_GroupLinks(t *testing.T) {
	type waiter struct {
		id      string
		blocker string // Row ID in the view by blocker
		kind    bool   // the blocker is not a session
		root    sessionInfo
	}
	random := rand.New(rand.NewPCG(7, 8))
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	pool := make([]sessionInfo, 12)
	for i := range pool {
		pool[i] = sessionInfo{
			loginTime:   time.Unix(int64(1000+i), 0),
			application: pick("Checkout", "Checkout", "Reports", "none", ""),
			host:        pick("web-1", "web-2", ""),
			login:       pick("shop", "report", ""),
		}
	}
	kinds := map[int]sessionhistory.Head{
		-2: sessionhistory.HeadTransaction,
		99: sessionhistory.HeadUnknown,
	}

	h := newWaitsHistory(t)
	var stored []waiter
	for at := 10; at <= 60; at += 10 {
		if at == 40 { // the login could not read the name of the job before
			pool[0].application = "Archive"
		} else if at == 10 {
			pool[0].application = "Job 0xE1"
		}
		var rows []*sessionRow
		block := func(blocker int, root waiter) {
			tree := []int{blocker}
			for range 1 + random.IntN(4) {
				id := 200 + len(stored)
				row := blockedRow(id, 0, tree[random.IntN(len(tree))])
				row.session = &sessionInfo{
					application: "waiting",
				}
				row.blockers[0].wait.time = time.Second
				row.wait = row.blockers[0].wait
				rows, tree = append(rows, row), append(tree, id)
				root.id = strconv.Itoa(id)
				stored = append(stored, root)
			}
		}
		for i, session := range pool {
			if i > 0 && random.IntN(2) == 0 {
				continue
			}
			row := idleRow(51 + i)
			row.session = &session
			rows = append(rows, row)
			block(51+i, waiter{
				blocker: (&sessionhistory.Session{
					ID:        51 + i,
					Head:      sessionhistory.HeadSession,
					LoginTime: session.loginTime,
				}).BlockerID(),
				root: session,
			})
		}
		for blocker, kind := range kinds {
			if random.IntN(2) == 0 {
				block(blocker, waiter{
					blocker: string(kind),
					kind:    true,
				})
			}
		}
		tree, err := linkBlockingTree(t.Context(), rows)
		require.NoError(t, err)
		sampled, heads := newSampledSessions(rows, tree)
		sessions := make([]sessionhistory.Session, len(sampled))
		for i := range sampled {
			sessions[i] = sampled[i].session()
		}
		sampledAt := h.start.Add(time.Duration(at) * time.Second)
		require.NoError(t, h.recorder.AddSample(t.Context(), sessionhistory.Sample{
			ID:              strconv.Itoa(at),
			Source:          sessionhistory.SourceAgent,
			Time:            sampledAt,
			ServerTime:      sampledAt,
			Interval:        10 * time.Second,
			Sessions:        len(sessions),
			BlockedSessions: countBlockedSessions(rows),
			Heads:           heads,
		}, sessions))
	}

	groupID := func(w waiter, value string) string {
		if w.kind {
			return w.blocker
		}
		return "=" + value
	}
	rowIDs := map[string]func(waiter) string{
		"blocker":     func(w waiter) string { return w.blocker },
		"application": func(w waiter) string { return groupID(w, w.root.application) },
		"host":        func(w waiter) string { return groupID(w, w.root.host) },
		"login":       func(w waiter) string { return groupID(w, w.root.login) },
	}
	require.Len(t, rowIDs, len(blockersViews))
	complete, unknown := 0, 0
	for _, filter := range []string{"all", "=Checkout", "=Archive", "=none", "=", "unknown session", "none"} {
		for view, rowID := range rowIDs {
			selections := map[string]string{
				paramServer:              "prod",
				paramBlockingView:        view,
				paramBlockingApplication: filter,
			}
			// 60 to 120 has no samples, so there is a row without a blocker.
			response := h.blocking(0, 120, selections)
			for _, row := range rowsByColumn(t, response) {
				id := row["Row ID"].(string)
				label := fmt.Sprintf("%s, %s, %s", view, filter, id)
				var want []string
				blockers := make(map[string]bool)
				selectable := true
				for _, w := range stored {
					if rowID(w) != id || filter != "all" && groupID(w, w.root.application) != filter {
						continue
					}
					want = append(want, w.id)
					blockers[w.blocker] = true
					// An empty value is not stored. In the view by blocker the ID is enough.
					if view != "blocker" && !w.kind && (id == "=" || filter == "=") {
						selectable = false
					}
				}
				method, selected := rowLinkTarget(response, "Blocked Sessions", row, selections)
				require.Equal(t, sessionHistoryMethodID, method)
				if selectable {
					complete++
				} else {
					unknown++
					want = nil
				}
				got, _ := storedSessions(t, h.callMethod(method, 0, 120, selected))
				assert.ElementsMatch(t, want, got, label)

				if view != "application" {
					assert.NotContains(t, linkNames(response), "Blockers")
					continue
				}
				method, selected = rowLinkTarget(response, "Blockers", row, selections)
				opened := make(map[string]bool)
				for _, blocker := range rowsByColumn(t, h.callMethod(method, 0, 120, selected)) {
					if blocker["Row ID"] != unsampledRowID {
						opened[blocker["Row ID"].(string)] = true
					}
				}
				assert.Equal(t, blockers, opened, label)
			}
		}
	}
	assert.Greater(t, complete, 50)
	assert.Greater(t, unknown, 5)
}

// The list of blockers is limited, but not before the application is selected.
func TestBlockingHistory_ApplicationBeforeLimit(t *testing.T) {
	h := newWaitsHistory(t)
	const crowd = blockingHistoryLimit + 20
	for i := range 8 {
		at := 10 * (i + 1)
		var heads []sessionhistory.Session
		for n := range crowd / 4 {
			// Each one is in two samples, so that the application has the same time as its blockers.
			heads = append(heads, rootBlocker(1000+i/2*1000+n, 2, 100*time.Millisecond, "Pool"))
		}
		h.blockers(
			at-10,
			at,
			sessionhistory.SourceAgent,
			append(heads, rootBlocker(60, 1, time.Millisecond, "Small"))...)
	}

	blockers := func(selections map[string]string) (applications []any) {
		for _, row := range tableRows(t, h.blocking(0, 80, selections), "Application") {
			applications = append(applications, row[0])
		}
		return applications
	}
	small := map[string]string{paramBlockingApplication: "=Small"}
	assert.Equal(t, []any{"Small"}, blockers(small))
	assert.Len(t, blockers(map[string]string{paramBlockingApplication: "=Pool"}), blockingHistoryLimit)

	rows := rowsByColumn(t, h.blocking(0, 80, map[string]string{paramBlockingView: "application"}))
	require.Len(t, rows, 2)
	assert.Equal(t, crowd, rows[0]["Blockers"])
	assert.Contains(t, rows[0]["Note"], "only the first 500")
}

func TestBlockingHistory_GroupNotes(t *testing.T) {
	type sample []sessionhistory.Session
	older := waitingFor(sessionhistory.HeadCircle, 70, 1, 1, time.Minute)
	older.RootBlocker = ""
	olderSession := rootBlocker(51, 1, time.Minute, "app")
	olderSession.RootBlocker = ""
	idle := rootBlocker(51, 1, time.Minute, "app")
	idle.Status = "sleeping"
	idleAfterAnother := idle
	idleAfterAnother.Query = "SELECT 1"
	var idleAfterMany sample
	for i := range mainValueLimit {
		blocker := rootBlocker(100+i, 2, time.Minute, "app")
		blocker.Status, blocker.Query = "sleeping", fmt.Sprintf("SELECT %d", i)
		idleAfterMany = append(idleAfterMany, blocker)
	}
	// The ranking of queries drops this one when another idle blocker comes after all of idleAfterMany.
	droppedQuery := rootBlocker(51, 2, time.Minute, "app")
	droppedQuery.Query = fmt.Sprintf("SELECT %d", mainValueLimit-1)
	tests := map[string]struct {
		samples []sample
		want    []string // parts of the note, none for no note
		without string
	}{
		"the blockers add up to the same": {
			samples: []sample{
				{rootBlocker(51, 1, time.Second, "app")},
				{rootBlocker(51, 1, 11*time.Second, "app")},
			},
		},
		"a little less": { // 48 of 50 seconds
			samples: []sample{
				{rootBlocker(51, 3, time.Second, "app")},
				{rootBlocker(52, 1, 4*time.Second, "app"), rootBlocker(51, 1, 9*time.Second, "app")},
			},
		},
		"a sixth less": { // 100.4 of 120 seconds
			samples: []sample{
				{rootBlocker(51, 5, time.Second, "app")},
				{rootBlocker(51, 5, 11*time.Second, "app"), rootBlocker(52, 2, 100*time.Millisecond, "app")},
			},
			want: []string{"add up to only 1m40s", "1 of 2"},
		},
		"much less": { // 6.2 of 20 seconds
			samples: []sample{
				{rootBlocker(51, 1, 100*time.Millisecond, "app")},
				{rootBlocker(52, 1, 3*time.Second, "app")},
			},
			want: []string{"add up to only 6s", "2 of 2"},
		},
		"one sample": {
			samples: []sample{{rootBlocker(51, 1, 25*time.Millisecond, "app")}},
			want:    []string{"single sample", "add up to only 50ms"},
		},
		"one sample of a long wait": {
			samples: []sample{{rootBlocker(51, 1, time.Minute, "app")}},
			want:    []string{"single sample"},
			without: "add up",
		},
		"an earlier version stored the kind of the blocker only": {
			samples: []sample{{older}, {older}},
			want:    []string{"earlier version"},
		},
		"idle blockers ran the main query last": {
			samples: []sample{{idle}, {rootBlocker(51, 2, time.Minute, "app")}},
			want:    []string{"For idle blockers, Main Query is the last one"},
		},
		"idle blockers ran the main query last, and many others": {
			samples: []sample{{idle}, {rootBlocker(51, 50, time.Minute, "app")}, idleAfterMany},
			want:    []string{"For idle blockers, Main Query is the last one"},
		},
		"idle blockers ran the main query last, before the ranking dropped it for a time": {
			samples: []sample{idleAfterMany, {idle}, {droppedQuery}},
			want:    []string{"For idle blockers, Main Query is the last one"},
		},
		"idle blockers ran another query last": {
			samples: []sample{{idleAfterAnother}, {rootBlocker(51, 2, time.Minute, "app")}},
		},
		"an earlier version stored the application of the blocker too": {
			samples: []sample{{olderSession}, {olderSession}},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			h := newWaitsHistory(t)
			for i, heads := range test.samples {
				h.blockers(10*i, 10*i+10, sessionhistory.SourceAgent, heads...)
			}
			// One more, because the timeframe must not end with the last blocker.
			end := 10*len(test.samples) + 10
			h.blockers(end-10, end, sessionhistory.SourceAgent)
			rows := rowsByColumn(t, h.blocking(0, end, map[string]string{paramBlockingView: "application"}))
			require.Len(t, rows, 1)
			if test.want == nil {
				assert.Nil(t, rows[0]["Note"])
			}
			for _, part := range test.want {
				assert.Contains(t, rows[0]["Note"], part)
			}
			if test.without != "" {
				assert.NotContains(t, rows[0]["Note"], test.without)
			}
		})
	}
}

func TestBlockingHistory_ManyApplications(t *testing.T) {
	h := newWaitsHistory(t)
	const applications = groupRows + 30
	var heads []sessionhistory.Session
	for i := range applications {
		heads = append(heads, rootBlocker(1000+i, 1+(applications-i)/100, time.Second, fmt.Sprintf("app-%03d", i)))
	}
	waited := 0
	for _, head := range heads {
		waited += head.BlockedSessions * 10
	}
	h.blockers(0, 10, sessionhistory.SourceAgent, heads...)

	response := h.blocking(0, 10, map[string]string{paramBlockingView: "application"})
	rows := rowsByColumn(t, response)
	require.Len(t, rows, groupRows+1)
	share := 0.0
	for _, row := range rows {
		share += row["Share"].(float64)
	}
	assert.InDelta(t, 100, share, 1e-6)
	other := rows[groupRows]
	assert.Equal(t, "[other]", other["Blocking Application"])
	assert.Equal(t, int64(30*10*1000), other["Total Wait"])
	require.Len(t, response.TimeChart.Series, chartSeries+1)
	inChart := 0.0
	for _, series := range response.TimeChart.Series {
		inChart += 10 * series.Values[0]
	}
	assert.InDelta(t, waited, inChart, 1e-6, "the last series has all that have none of their own")
	assert.Len(t, response.RequiredParams[2].Options, 1+filterChoices)

	for _, link := range []string{"Blockers", "Blocked Sessions"} {
		method, selected := rowLinkTarget(response, link, other, map[string]string{paramServer: "prod"})
		opened := h.callMethod(method, 0, 10, selected)
		if link == "Blocked Sessions" {
			sessions, _ := storedSessions(t, opened)
			assert.Empty(t, sessions)
		} else {
			assert.Empty(t, rowsByColumn(t, opened))
		}
	}
}

func TestBlockingHistory_Selectors(t *testing.T) {
	h := newWaitsHistory(t)
	h.blockers(0, 10, sessionhistory.SourceAgent,
		rootBlocker(51, 1, time.Second, "Billing"),
		rootBlocker(52, 3, time.Second, "Checkout"),
		waitingFor(sessionhistory.HeadCircle, 70, 2, 2, time.Second),
	)
	options := func(response *funcapi.FunctionResponse) (ids []string) {
		t.Helper()
		require.Equal(t, 200, response.Status, response.Message)
		i := slices.IndexFunc(response.RequiredParams, func(p funcapi.ParamConfig) bool {
			return p.ID == paramBlockingApplication
		})
		require.GreaterOrEqual(t, i, 0)
		for _, option := range response.RequiredParams[i].Options {
			assert.NotEmpty(t, option.Name, option.ID)
			ids = append(ids, option.ID)
		}
		return ids
	}

	// Old addresses and links of other dashboards have the server only.
	onlyServer := h.blocking(0, 10, map[string]string{paramServer: "prod"})
	assert.Contains(t, onlyServer.Columns, "Blocker")
	assert.Equal(t, []string{"all", "=Checkout", "circle", "=Billing"}, options(onlyServer))
	for _, param := range onlyServer.RequiredParams[1:] {
		assert.True(t, param.UniqueView, "the columns and the chart of %s must not stay when it changes", param.ID)
		assert.Equal(t, []string{paramServer}, param.DependsOn,
			"the dashboard opens such a link only when it knows that the server decides about %s", param.ID)
	}
	require.NoError(t, funcapi.ValidateParamDependencies(onlyServer.RequiredParams))

	checkout := h.blocking(0, 10, map[string]string{paramBlockingApplication: "=Checkout"})
	assert.Equal(t, options(onlyServer), options(checkout), "a filter still offers the other applications")
	assert.True(t, onlyServer.RequiredParams[2].AcceptsUnlisted,
		"the dashboard drops an application of a link that the first answer does not list")
	// A link can open an application that is not in the timeframe.
	for _, gone := range []string{"=Archive", "distributed transaction"} {
		response := h.blocking(0, 10, map[string]string{paramBlockingApplication: gone})
		assert.Contains(t, options(response), gone)
		assert.Empty(t, response.Data)
	}

	for name, selections := range map[string]map[string]string{
		"an unknown view":                   {paramBlockingView: "database"},
		"an application without equal sign": {paramBlockingApplication: "Checkout"},
		"a head that is a session":          {paramBlockingApplication: "session"},
	} {
		assert.Equal(t, 400, h.blocking(0, 10, selections).Status, name)
	}

	info := NewHistoryHandler(h.store).(funcapi.RawMethodHandler).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: blockingHistoryMethodID,
		Info:   true,
	})
	assert.Equal(t, []string{"all"}, options(info), "no names before the first request")
}
