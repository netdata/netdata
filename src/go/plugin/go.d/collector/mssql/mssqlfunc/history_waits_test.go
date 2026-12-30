// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"encoding/json"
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
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

// waitsHistory writes samples to the history of the job "prod" for the tests of Query Waits.
type waitsHistory struct {
	t        testing.TB
	store    *sessionhistory.Store
	recorder *sessionhistory.Recorder
	// start is a full hour, so that bars of a minute and an hour start there.
	start time.Time
}

func newWaitsHistory(t testing.TB) *waitsHistory {
	t.Helper()
	store := sessionhistorytest.Run(t)
	recorder, err := store.Record(t.Context(), "prod", sessionhistory.DefaultPolicy())
	require.NoError(t, err)
	return &waitsHistory{
		t:        t,
		store:    store,
		recorder: recorder,
		start:    time.Now().Truncate(time.Hour).Add(-3 * time.Hour),
	}
}

// sample adds a sample that stands for the given seconds after start. More sessions were active than it has rows when
// unstored is not zero.
func (h *waitsHistory) sample(from, to, unstored int, sessions ...sessionhistory.Session) {
	h.t.Helper()
	at := h.start.Add(time.Duration(to) * time.Second)
	require.NoError(h.t, h.recorder.AddSample(h.t.Context(), sessionhistory.Sample{
		ID:         fmt.Sprintf("s%d", to),
		Source:     sessionhistory.SourceAgent,
		Time:       at,
		ServerTime: at,
		Interval:   time.Duration(to-from) * time.Second,
		Sessions:   len(sessions) + unstored,
	}, sessions))
}

// call requests the timeframe between two seconds after start.
func (h *waitsHistory) call(from, to int, selections map[string]string) *funcapi.FunctionResponse {
	return h.callMethod(queryWaitsMethodID, from, to, selections)
}

func (h *waitsHistory) callMethod(method string, from, to int, selections map[string]string) *funcapi.FunctionResponse {
	h.t.Helper()
	selected := make(map[string][]string)
	for param, value := range selections {
		selected[param] = []string{value}
	}
	payload, err := json.Marshal(map[string]any{
		"after":      h.start.Unix() + int64(from),
		"before":     h.start.Unix() + int64(to),
		"selections": selected,
	})
	require.NoError(h.t, err)
	return NewHistoryHandler(h.store).(funcapi.RawMethodHandler).HandleRaw(h.t.Context(), funcapi.RawMethodRequest{
		Method:  method,
		Payload: payload,
	})
}

// running returns a request. The database "" and the hash "" are values that SQL Server did not give.
func running(id int, database, hash, waitType, application string) sessionhistory.Session {
	s := sessionhistory.Session{
		ID:          id,
		Role:        sessionhistory.RoleRunning,
		Request:     &sessionhistory.Request{},
		Database:    database,
		QueryHash:   hash,
		WaitType:    waitType,
		Application: application,
		Host:        "web-1",
		Login:       "shop",
	}
	if hash != "" {
		s.Query = "SELECT " + hash
	}
	return s
}

func TestQueryWaits(t *testing.T) {
	h := newWaitsHistory(t)
	blocked := func(id int, hash, waitType, application string) sessionhistory.Session {
		s := running(id, "Shop", hash, waitType, application)
		s.Role = sessionhistory.RoleBlocked
		s.Root = &sessionhistory.Root{
			Session:     63,
			Application: "Management Studio",
		}
		return s
	}
	idleBlocker := sessionhistory.Session{
		ID:              63,
		Role:            sessionhistory.RoleRootBlocker,
		Head:            sessionhistory.HeadSession,
		BlockedSessions: 2,
		Application:     "Management Studio",
		QueryHash:       "0x99",
	}
	parallel := running(56, "Shop", "0x03", "CXPACKET", "Reports")
	parallel.WorkerActivity = "PAGEIOLATCH_SH"
	backup := running(57, "master", "", "BACKUPIO", "Agent job")
	backup.Command = "BACKUP DATABASE"

	h.sample(
		0,
		10,
		0,
		blocked(51, "0x01", "LCK_M_S", "Checkout"),
		blocked(52, "0x01", "LCK_M_S", "Checkout"),
		idleBlocker,
	)
	h.sample(10, 20, 0, blocked(51, "0x01", "LCK_M_S", "Checkout"), running(52, "Shop", "0x01", "", "Reports"))
	h.sample(20, 30, 0, running(58, "Shop", "0x04", "WAITFOR", "Checkout"))
	h.sample(30, 40, 0, parallel, backup)
	h.sample(40, 50, 0)
	h.sample(50, 60, 3, running(59, "Test", "0x01", "ASYNC_NETWORK_IO", "Checkout"))
	// 60-90 has no samples.
	h.sample(90, 120, 0)

	columns := []string{
		"Query", "Total Time", "Main Wait", "Main Blocker", "Database", "Share", "Lock", "CPU", "Disk", "Other",
		"Main Application", "Seen In",
	}
	const seconds = 1000
	response := h.call(0, 120, nil)
	require.Equal(t, 200, response.Status, response.Message)
	require.NoError(t, funcapi.ValidateTimeChart(response.TimeChart))
	require.NoError(t, funcapi.ValidateRowLinks(response.RowLinks, response.Columns, response.RequiredParams))
	assert.Equal(t, [][]any{
		{"Not recorded", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil},
		{
			"SELECT 0x01", int64(40 * seconds), "LCK_M_S", "Session 63 (Management Studio)", "Shop", 40.0,
			int64(30 * seconds), int64(10 * seconds), int64(0), int64(0), "Checkout", "2 of 7 samples",
		},
		{
			"SELECT 0x03", int64(10 * seconds), "PAGEIOLATCH_SH", nil, "Shop", 10.0,
			int64(0), int64(0), int64(10 * seconds), int64(0), "Reports", "1 of 7 samples",
		},
		{
			"SELECT 0x01", int64(10 * seconds), "ASYNC_NETWORK_IO", nil, "Test", 10.0,
			int64(0), int64(0), int64(0), int64(10 * seconds), "Checkout", "1 of 7 samples",
		},
		{
			"BACKUP DATABASE", int64(10 * seconds), "BACKUPIO", nil, "master", 10.0,
			int64(0), int64(0), int64(10 * seconds), int64(0), "Agent job", "1 of 7 samples",
		},
		{"[not stored]", int64(30 * seconds), nil, nil, nil, 30.0, nil, nil, nil, nil, nil, "1 of 7 samples"},
	}, tableRows(t, response, columns...))
	notes := tableRows(t, response, "Note")
	assert.Contains(t, notes[0][0], "Nothing is stored for this time")
	assert.Contains(t, notes[5][0], "at most 200")

	chart := response.TimeChart
	assert.Equal(t, h.start, chart.Start.Local())
	assert.Equal(t, time.Minute, chart.BarWidth)
	assert.Equal(t, 2, chart.Bars)
	assert.Equal(t, []funcapi.TimeChartSeries{
		{
			ID: queryOptionID(sessionhistory.QueryID{
				Database: "Shop",
				Hash:     "0x01",
			}),
			Name:   "SELECT 0x01 · Shop",
			Values: []float64{40.0 / 60, 0}, // the second minute has samples for 30 seconds, without any session
		},
		{
			ID: queryOptionID(sessionhistory.QueryID{
				Database: "Shop",
				Hash:     "0x03",
			}),
			Name:   "SELECT 0x03 · Shop",
			Values: []float64{10.0 / 60, 0},
		},
		{
			ID: queryOptionID(sessionhistory.QueryID{
				Database: "Test",
				Hash:     "0x01",
			}),
			Name:   "SELECT 0x01 · Test",
			Values: []float64{10.0 / 60, 0},
		},
		{
			ID: queryOptionID(sessionhistory.QueryID{
				Database: "master",
				Command:  "BACKUP DATABASE",
			}),
			Name:   "BACKUP DATABASE · master",
			Values: []float64{10.0 / 60, 0},
		},
		{
			ID:     "not_stored",
			Name:   "[not stored]",
			Values: []float64{30.0 / 60, 0},
		},
	}, chart.Series)

	byApplication := h.call(0, 60, map[string]string{paramQueryWaitsView: "application"})
	assert.Equal(t, [][]any{
		{"Checkout", int64(40 * seconds), "LCK_M_S", "SELECT 0x01", "Session 63 (Management Studio)", "3 of 6 samples"},
		{"Reports", int64(20 * seconds), "CPU", "SELECT 0x01", nil, "2 of 6 samples"},
		{"Agent job", int64(10 * seconds), "BACKUPIO", "BACKUP DATABASE", nil, "1 of 6 samples"},
		{"[not stored]", int64(30 * seconds), nil, nil, nil, "1 of 6 samples"},
	}, tableRows(t, byApplication, "Application", "Total Time", "Main Wait", "Main Query", "Main Blocker", "Seen In"))
}

// TestQueryWaits_ChartAndTableAgree compares the answers with a count of each single second.
func TestQueryWaits_ChartAndTableAgree(t *testing.T) {
	type active struct {
		query                             sessionhistory.QueryID
		waitType, category                string // empty for a session that does not count
		application, host, login, dbValue string
	}
	type sample struct {
		from, to, unstored int
		active             []active
	}
	waits := []struct{ stored, worker, waitType, category string }{
		{"", "", "CPU", "CPU"},
		{"SOS_SCHEDULER_YIELD", "", "SOS_SCHEDULER_YIELD", "CPU"},
		{"LCK_M_S", "", "LCK_M_S", "Lock"},
		{"PAGEIOLATCH_SH", "", "PAGEIOLATCH_SH", "Buffer IO"},
		{"WRITELOG", "", "WRITELOG", "Tran Log IO"},
		{"THREADPOOL", "", "THREADPOOL", "Worker Thread"},
		{"CXPACKET", "", "CXPACKET", "Parallelism"},
		{"CXPACKET", "CPU", "CPU", "CPU"},
		{"CXPACKET", "PAGEIOLATCH_SH", "PAGEIOLATCH_SH", "Buffer IO"},
		{"WAITFOR", "", "", ""},
	}
	random := rand.New(rand.NewPCG(1, 2))
	pick := func(values ...string) string { return values[random.IntN(len(values))] }

	h := newWaitsHistory(t)
	var samples []sample
	for at := 0; at < 1200; {
		if at > 0 && random.IntN(8) == 0 {
			at += 15 + random.IntN(90) // no samples
		}
		s := sample{
			from:     max(0, at-random.IntN(4)), // some overlap
			to:       at + 8 + random.IntN(5),
			unstored: max(0, random.IntN(5)-2),
		}
		at = s.to
		var sessions []sessionhistory.Session
		for id := range random.IntN(20) {
			wait := waits[random.IntN(len(waits))]
			stored := running(51+id, pick("Shop", "Shop", "Test", ""), "", wait.stored,
				pick("Checkout", "Checkout", "Reports", "", "[other]", "all"))
			stored.WorkerActivity = wait.worker
			stored.Host, stored.Login = pick("web-1", "web-2", ""), pick("shop", "report")
			stored.Command = pick("SELECT", "UPDATE")
			if random.IntN(10) > 0 {
				stored.QueryHash = fmt.Sprintf("0x%02d", random.IntN(12))
			}
			sessions = append(sessions, stored)
			query := sessionhistory.QueryID{
				Database: stored.Database,
				Hash:     stored.QueryHash,
			}
			if query.Hash == "" {
				query.Command = stored.Command
			}
			s.active = append(s.active, active{
				query, wait.waitType, wait.category, stored.Application, stored.Host, stored.Login, stored.Database,
			})
		}
		samples = append(samples, s)
		h.sample(s.from, s.to, s.unstored, sessions...)
	}

	// Both ends are inside a sample.
	from, to := samples[1].from+5, samples[len(samples)-2].to-3
	const width = 60
	bars := (to-1)/width - from/width + 1
	require.Zero(t, from/width)
	query := sessionhistory.QueryID{
		Database: "Shop",
		Hash:     "0x03",
	}
	filters := map[string]map[string]string{
		"all":                {},
		"one query":          {paramQueryWaitsQuery: queryOptionID(query)},
		"one application":    {paramQueryWaitsApplication: "=Checkout"},
		"application [all]":  {paramQueryWaitsApplication: "=all"},
		"without a name":     {paramQueryWaitsApplication: "="},
		"query, application": {paramQueryWaitsQuery: queryOptionID(query), paramQueryWaitsApplication: "=Checkout"},
	}
	groups := map[string]func(active) string{
		"query":         func(a active) string { return queryOptionID(a.query) },
		"wait_category": func(a active) string { return "=" + a.category },
		"wait_type":     func(a active) string { return "=" + a.waitType },
		"application":   func(a active) string { return "=" + a.application },
		"host":          func(a active) string { return "=" + a.host },
		"login":         func(a active) string { return "=" + a.login },
		"database":      func(a active) string { return "=" + a.dbValue },
	}
	require.Len(t, groups, len(queryWaitsViews))
	for filter, selections := range filters {
		for view, group := range groups {
			t.Run(view+", "+filter, func(t *testing.T) {
				recorded := make([]int, bars)
				want := make(map[string][]int) // seconds by group and bar
				count := func(id string, bar, sessions int) {
					if want[id] == nil {
						want[id] = make([]int, bars)
					}
					want[id][bar] += sessions
				}
				for second := from; second < to; second++ {
					i := slices.IndexFunc(samples, func(s sample) bool { return s.to > second })
					if samples[i].from > second {
						continue
					}
					bar := second / width
					recorded[bar]++
					if len(selections) == 0 && samples[i].unstored > 0 {
						count(notStoredWaitsID, bar, samples[i].unstored)
					}
					for _, a := range samples[i].active {
						selectedQuery, byQuery := selections[paramQueryWaitsQuery]
						selectedApplication, byApplication := selections[paramQueryWaitsApplication]
						if a.waitType == "" || byQuery && queryOptionID(a.query) != selectedQuery ||
							byApplication && "="+a.application != selectedApplication {
							continue
						}
						count(group(a), bar, 1)
					}
				}

				request := maps.Clone(selections)
				request[paramQueryWaitsView] = view
				response := h.call(from, to, request)

				got := make(map[string]int64)
				share := 0.0
				var ranked []string
				for _, row := range rowsByColumn(t, response) {
					id := row["Row ID"].(string)
					total, ok := row["Total Time"].(int64)
					if !ok {
						assert.NotNil(t, row["Note"], "a row without time says why")
						continue
					}
					got[id] = total
					share += row["Share"].(float64)
					if id == notStoredWaitsID {
						continue
					}
					ranked = append(ranked, id)
					assert.Equal(t, total,
						row["Lock"].(int64)+row["CPU"].(int64)+row["Disk"].(int64)+row["Other"].(int64), id)
				}
				wantTotals := make(map[string]int64)
				for id, seconds := range want {
					for _, n := range seconds {
						wantTotals[id] += int64(n) * 1000
					}
				}
				assert.Equal(t, wantTotals, got)
				assert.InDelta(t, 100, share, 0.001)

				// The chart shows the first rows of the table, and the others together.
				wantSeries := make(map[string][]int)
				for i, id := range ranked {
					if i >= queryWaitsSeries {
						id = otherWaitsID
					}
					if wantSeries[id] == nil {
						wantSeries[id] = make([]int, bars)
					}
					for bar, n := range want[ranked[i]] {
						wantSeries[id][bar] += n
					}
				}
				if seconds, ok := want[notStoredWaitsID]; ok {
					wantSeries[notStoredWaitsID] = seconds
				}
				chart := response.TimeChart
				require.NoError(t, funcapi.ValidateTimeChart(chart))
				assert.Equal(t, bars, chart.Bars)
				assert.Equal(t, h.start.Unix(), chart.Start.Unix())
				require.Len(t, chart.Series, len(wantSeries))
				for _, series := range chart.Series {
					for bar, value := range series.Values {
						if recorded[bar] == 0 {
							assert.True(t, math.IsNaN(value), "%s, bar %d without samples", series.Name, bar)
							continue
						}
						assert.InDelta(t, float64(wantSeries[series.ID][bar])/float64(recorded[bar]), value, 1e-9,
							"%s, bar %d", series.Name, bar)
					}
				}
			})
		}
	}
}

func TestQueryWaits_TimeWithoutSamples(t *testing.T) {
	h := newWaitsHistory(t)
	session := running(51, "Shop", "0x01", "", "Checkout")
	for at := 10; at <= 60; at += 10 {
		h.sample(at-10, at, 0, session)
	}
	for at := 190; at <= 300; at += 10 {
		h.sample(at-10, at, 0)
	}

	response := h.call(0, 300, nil)
	require.Len(t, response.TimeChart.Series, 1)
	values := response.TimeChart.Series[0].Values
	require.Len(t, values, 5)
	assert.Equal(t, 1.0, values[0])
	assert.True(t, math.IsNaN(values[1]) && math.IsNaN(values[2]), "nobody knows: %v", values)
	assert.Equal(t, []float64{0, 0}, values[3:], "no session was active")

	t.Run("a timeframe without active sessions", func(t *testing.T) {
		response := h.call(180, 300, nil)
		assert.Empty(t, rowsByColumn(t, response))
		assert.Equal(t, 2, response.TimeChart.Bars)
		assert.Empty(t, response.TimeChart.Series)
		require.NoError(t, funcapi.ValidateTimeChart(response.TimeChart))
	})
	t.Run("a timeframe without samples", func(t *testing.T) {
		response := h.call(70, 170, nil)
		assert.Equal(t, [][]any{{"Not recorded", nil}}, tableRows(t, response, "Query", "Total Time"))
		assert.Equal(t, 2, response.TimeChart.Bars)
	})
	t.Run("bars keep their time when the timeframe moves on", func(t *testing.T) {
		a, b := h.call(20, 240, nil).TimeChart, h.call(35, 255, nil).TimeChart
		assert.Equal(t, a.Start, b.Start)
		assert.Equal(t, a.Series[0].ID, b.Series[0].ID)
		assert.Equal(t, 1.0, a.Series[0].Values[0], "a bar that is partly outside still has the right height")
		assert.Equal(t, 1.0, b.Series[0].Values[0])
	})
}

func TestNewWaitBars(t *testing.T) {
	day := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		after, length time.Duration
		start, width  time.Duration
		count         int
	}{
		"no time":             {after: 30 * time.Second, width: time.Minute, count: 1},
		"seconds":             {after: 30 * time.Second, length: 10 * time.Second, width: time.Minute, count: 1},
		"an hour":             {length: time.Hour, width: time.Minute, count: 60},
		"an hour, not at :00": {after: 30 * time.Second, length: time.Hour, width: time.Minute, count: 61},
		"6 hours": {
			after:  time.Hour + 7*time.Minute,
			length: 6 * time.Hour,
			start:  time.Hour + 6*time.Minute,
			width:  6 * time.Minute,
			count:  61,
		},
		"a day": {length: 24 * time.Hour, width: 24 * time.Minute, count: 60},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			bars := newWaitBars(day.Add(test.after), day.Add(test.after+test.length))
			assert.Equal(t, test.width, bars.width)
			assert.Equal(t, test.start, bars.start.Sub(day))
			assert.Equal(t, test.count, bars.count)
		})
	}
}

func TestQueryWaits_RowLimit(t *testing.T) {
	h := newWaitsHistory(t)
	const queries = queryWaitsRows + 50
	for at := 10; at <= 60; at += 10 {
		var sessions []sessionhistory.Session
		for i := range queries {
			if i <= at { // the first ones are in more samples
				sessions = append(sessions, running(i, "Shop", fmt.Sprintf("0x%04d", i), "", "Checkout"))
			}
		}
		if at == 60 {
			for i := 61; i < queries; i++ {
				sessions = append(sessions, running(i, "Shop", fmt.Sprintf("0x%04d", i), "", "Checkout"))
			}
		}
		h.sample(at-10, at, 0, sessions...)
	}

	rows := rowsByColumn(t, h.call(0, 60, nil))
	require.Len(t, rows, queryWaitsRows+1)
	assert.Equal(t, "SELECT 0x0000", rows[0]["Query"])
	other := rows[queryWaitsRows]
	assert.Equal(t, "[other]", other["Query"])
	assert.Equal(t, int64(50*10*1000), other["Total Time"])
	assert.Equal(t, int64(50*10*1000), other["CPU"])
	assert.Equal(t, "All queries after the 200 with the most time.", other["Note"])
}

// A server can run any number of different queries in a timeframe.
func TestWaitTimes_GroupLimit(t *testing.T) {
	const (
		interval  = 10 * time.Second
		samples   = 1000
		perSample = 50 // different queries, each of them seen once
	)
	start := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	parts := make([]sessionhistory.SampledPart, samples)
	for i := range parts {
		parts[i].From = start.Add(time.Duration(i) * interval)
		parts[i].To = parts[i].From.Add(interval)
	}
	bars := newWaitBars(start, parts[samples-1].To)
	times := newWaitTimes(queryWaitsViews[0], queryWaitsFilter{}, bars, parts)
	request := func(sample int, hash, application string) {
		times.add(&sessionhistory.ActiveRequest{
			Sample: sample,
			Query: sessionhistory.QueryID{
				Hash: hash,
			},
			WaitType:    "CPU",
			Application: application,
		})
	}
	most := 0
	for i := range samples {
		for n := range perSample {
			id := strconv.Itoa(i*perSample + n)
			request(i, id, "app-"+id)
		}
		request(i, "always", "steady")
		if i >= samples-20 {
			request(i, "late", "late")
		}
		most = max(most, len(times.lines), len(times.queries.times), len(times.applications.times))
	}

	assert.LessOrEqual(t, most, queryWaitsGroupLimit)
	report := newQueryWaitsReport(times, queryWaitsRequest{
		view: queryWaitsViews[0],
	})
	require.Len(t, report.listed, queryWaitsRows)
	assert.Equal(t, "always", report.listed[0].group.query.Hash)
	assert.Equal(t, samples*interval, report.listed[0].total)
	assert.Equal(t, "late", report.listed[1].group.query.Hash, "a query that starts late still ranks")
	assert.Equal(t, 20*interval, report.listed[1].total)
	assert.Equal(t, []string{"steady", "late"}, report.applicationChoices[:2])

	var total, inBars time.Duration
	for _, line := range append(report.listed, report.other) {
		total += line.total
		for _, d := range line.byBar {
			inBars += d
		}
	}
	assert.Equal(t, (samples*(perSample+1)+20)*interval, total, "no time is lost")
	assert.Equal(t, total, inBars)
	rows := report.rows()
	assert.Contains(t, rows[len(rows)-1].note, "more than 5000 different ones")
}

func TestTally_MainKey(t *testing.T) {
	const second = time.Second
	type entry struct {
		key      string
		duration time.Duration
	}
	many := func(n int, prefix string, duration time.Duration) []entry {
		entries := make([]entry, n)
		for i := range entries {
			entries[i] = entry{fmt.Sprintf("%s%04d", prefix, i), duration}
		}
		return entries
	}
	var lateAmongMany []entry
	for i, e := range many(5000, "small", 10*second) {
		lateAmongMany = append(lateAmongMany, e)
		if i >= 1000 {
			lateAmongMany = append(lateAmongMany, entry{"late", 10 * second})
		}
	}
	tests := map[string]struct {
		entries []entry
		want    string
	}{
		"one that comes back after it was dropped": {
			entries: append(many(100, "q", 10*second), entry{"q0100", 10 * second}, entry{"q0099", 10 * second}),
			want:    "q0099",
		},
		"one that starts late, among many small ones": {
			entries: append(many(50, "old", 1000*second), lateAmongMany...),
			want:    "late",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var tallied tally[string]
			for i, e := range test.entries {
				tallied.add(e.key, e.duration, i, queryWaitsDetailLimit, strings.Compare)
			}
			assert.Equal(t, test.want, tallied.ranked(strings.Compare)[0])
		})
	}
}

// The key that a tally ranks first has at most 2 % of the whole time less than the real first one, and a key with more
// than 2 % is never lost.
func TestTally_Bound(t *testing.T) {
	for seed := range uint64(300) {
		random := rand.New(rand.NewPCG(seed, 1))
		// Some keys come at the start only, some come again and again from a point in time on, and most come once.
		start, startDuration := random.IntN(150), 1+random.IntN(100)
		steady := 1 + random.IntN(60)
		once := random.Float64()
		var tallied tally[int]
		full := make(map[int]time.Duration)
		var total time.Duration
		for i := range 5000 {
			key, duration := 1000+i, 1
			if i < start {
				key, duration = i, startDuration
			} else if k := random.IntN(steady); random.Float64() > once && i > k*5000/steady {
				key, duration = 500+k, 1+random.IntN(3)
			}
			d := time.Duration(duration) * time.Second
			tallied.add(key, d, i, queryWaitsDetailLimit, cmp.Compare)
			require.LessOrEqual(t, len(tallied.times), queryWaitsDetailLimit)
			full[key] += d
			total += d
		}
		most := slices.Max(slices.Collect(maps.Values(full)))
		named := tallied.ranked(cmp.Compare)[0]
		assert.LessOrEqual(t, most-full[named], total/50, "seed %d", seed)
		for key, d := range full {
			if d > total/50 {
				assert.Contains(t, tallied.times, key, "seed %d", seed)
			}
		}
	}
}

func TestQueryWaits_Selectors(t *testing.T) {
	h := newWaitsHistory(t)
	h.sample(0, 10, 0,
		running(51, "Shop", "0x01", "", "Checkout"),
		running(52, "Shop", "0x01", "", "Checkout"),
		running(53, "Shop", "0x02", "", "Reports"),
		running(54, "", "", "", ""),
	)
	names := func(response *funcapi.FunctionResponse, param string) []string {
		t.Helper()
		require.Equal(t, 200, response.Status, response.Message)
		i := slices.IndexFunc(response.RequiredParams, func(p funcapi.ParamConfig) bool { return p.ID == param })
		require.GreaterOrEqual(t, i, 0)
		var names []string
		for _, option := range response.RequiredParams[i].Options {
			names = append(names, option.Name)
		}
		return names
	}
	checkout := map[string]string{paramQueryWaitsApplication: "=Checkout"}
	gone := queryOptionID(sessionhistory.QueryID{
		Database: "Shop",
		Hash:     "0x09",
	})

	all := h.call(0, 10, nil)
	for _, param := range all.RequiredParams {
		assert.NotEqual(t, funcapi.ParamQuery, param.ID, "dashboards send the text of a search under this name")
	}
	assert.Equal(
		t,
		[]string{"All queries", "SELECT 0x01 · Shop", "[not known]", "SELECT 0x02 · Shop"},
		names(all, paramQueryWaitsQuery),
	)
	assert.Equal(
		t,
		[]string{"All applications", "Checkout", "[not known]", "Reports"},
		names(all, paramQueryWaitsApplication),
	)
	assert.Equal(t, []string{"All queries", "SELECT 0x01 · Shop"}, names(h.call(0, 10, checkout), paramQueryWaitsQuery))
	assert.Equal(t, []string{"All applications", "Checkout", "[not known]", "Reports"},
		names(h.call(0, 10, checkout), paramQueryWaitsApplication), "a filter still offers the other applications")
	// A row link can open a query that is not in the timeframe.
	unlisted := h.call(0, 10, map[string]string{paramQueryWaitsQuery: gone})
	assert.Contains(t, names(unlisted, paramQueryWaitsQuery), "0x09 · Shop")
	assert.Empty(t, unlisted.Data)

	for name, selections := range map[string]map[string]string{
		"an unknown view":                   {paramQueryWaitsView: "session"},
		"a query that is not an ID":         {paramQueryWaitsQuery: "SELECT 1"},
		"an ID of another selector":         {paramQueryWaitsQuery: statementID("Shop", 7)},
		"an application without equal sign": {paramQueryWaitsApplication: "Checkout"},
	} {
		assert.Equal(t, 400, h.call(0, 10, selections).Status, name)
	}

	info := NewHistoryHandler(h.store).(funcapi.RawMethodHandler).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: queryWaitsMethodID,
		Info:   true,
	})
	assert.Equal(
		t,
		[]string{"All queries"},
		names(info, paramQueryWaitsQuery),
		"no query text before the first request",
	)
	assert.Equal(t, []string{"All applications"}, names(info, paramQueryWaitsApplication))
	assert.Nil(t, info.TimeChart)
}

func TestQueryWaits_RowLinks(t *testing.T) {
	h := newWaitsHistory(t)
	command := running(55, "Shop", "", "", "Checkout")
	command.Command = "COMMIT TRANSACTION"
	other := running(56, "Shop", "", "", "Checkout")
	other.Command = "BACKUP DATABASE"
	h.sample(0, 10, 0,
		running(51, "Shop", "0x01", "LCK_M_S", "Checkout"),
		running(52, "Shop", "0x01", "", "Reports"),
		running(53, "Test", "0x01", "", "Checkout"),
		running(54, "Shop", "0x02", "", "Checkout"),
		command, other,
	)
	h.sample(10, 20, 1)

	// follow returns the answer of the Function that the link of each row opens, by the text of the first column.
	follow := func(name string, selections map[string]string) map[string]*funcapi.FunctionResponse {
		t.Helper()
		selections[paramServer] = "prod"
		response := h.call(0, 60, selections)
		require.Contains(t, linkNames(response), name)
		opened := make(map[string]*funcapi.FunctionResponse)
		for _, row := range rowsByColumn(t, response) {
			var label string
			for column, meta := range response.Columns {
				if meta.(map[string]any)["index"] == 0 {
					label = fmt.Sprint(row[column])
				}
			}
			if database, ok := row["Database"].(string); ok && database != label {
				label += ", " + database
			}
			method, selected := rowLinkTarget(response, name, row, selections)
			opened[label] = h.callMethod(method, 0, 60, selected)
		}
		return opened
	}
	sessions := func(selections map[string]string) map[string][]string {
		t.Helper()
		got := make(map[string][]string)
		for label, response := range follow("Sessions", selections) {
			got[label], _ = storedSessions(t, response)
		}
		return got
	}

	assert.Equal(t, map[string][]string{
		"SELECT 0x01, Shop":        {"51", "52"},
		"SELECT 0x01, Test":        {"53"},
		"SELECT 0x02, Shop":        {"54"},
		"COMMIT TRANSACTION, Shop": {"55"},
		"BACKUP DATABASE, Shop":    {"56"},
		"[not stored]":             nil,
		"Not recorded":             nil,
	}, sessions(map[string]string{}))
	assert.Equal(t, map[string][]string{
		"SELECT 0x01, Shop": {"52"},
		"[not stored]":      nil,
		"Not recorded":      nil,
	}, sessions(map[string]string{paramQueryWaitsApplication: "=Reports"}))
	shop := queryOptionID(sessionhistory.QueryID{
		Database: "Shop",
		Hash:     "0x01",
	})
	assert.Equal(t, map[string][]string{
		"Checkout":     {"51"},
		"Reports":      {"52"},
		"[not stored]": nil,
		"Not recorded": nil,
	}, sessions(map[string]string{paramQueryWaitsView: "application", paramQueryWaitsQuery: shop}))
	assert.Equal(t, map[string][]string{
		"Lock":         {"51", "52"},
		"CPU":          {"51", "52"},
		"[not stored]": nil,
		"Not recorded": nil,
	}, sessions(map[string]string{paramQueryWaitsView: "wait_category", paramQueryWaitsQuery: shop}))
	assert.NotContains(t, linkNames(h.call(0, 60, map[string]string{paramQueryWaitsView: "wait_category"})), "Sessions",
		"Session History cannot select what a request did")

	waits := make(map[string][][]any)
	for label, response := range follow("Waits of This Query", map[string]string{paramQueryWaitsApplication: "=Checkout"}) {
		waits[label] = tableRows(t, response, "Wait Category", "Total Time")
	}
	notRecorded, notStored := []any{"Not recorded", nil}, []any{"[not stored]", nil}
	assert.Equal(t, map[string][][]any{
		"SELECT 0x01, Shop":        {notRecorded, {"Lock", int64(10000)}, notStored},
		"SELECT 0x01, Test":        {notRecorded, {"CPU", int64(10000)}, notStored},
		"SELECT 0x02, Shop":        {notRecorded, {"CPU", int64(10000)}, notStored},
		"COMMIT TRANSACTION, Shop": {notRecorded, {"CPU", int64(10000)}, notStored},
		"BACKUP DATABASE, Shop":    {notRecorded, {"CPU", int64(10000)}, notStored},
		"[not stored]":             {notRecorded},
		"Not recorded":             {notRecorded},
	}, waits)

	for label, response := range follow("Blockers in This Timeframe", map[string]string{}) {
		assert.Equal(t, 200, response.Status, label)
	}
}

func linkNames(response *funcapi.FunctionResponse) []string {
	var names []string
	for _, link := range response.RowLinks {
		names = append(names, link.Name)
	}
	return names
}

// rowLinkTarget returns the method that a link of a row opens, and what it selects there. Like the dashboard, it leaves
// out a parameter without a value.
func rowLinkTarget(
	response *funcapi.FunctionResponse,
	name string,
	row map[string]any,
	selections map[string]string,
) (method string, selected map[string]string) {
	link := response.RowLinks[slices.Index(linkNames(response), name)]
	selected = make(map[string]string)
	for _, s := range link.Selections {
		if s.Selection != "" {
			if value, ok := selections[s.Selection]; ok {
				selected[s.Param] = value
			}
		} else if value := row[s.Column]; value != nil {
			selected[s.Param] = value.(string)
		}
	}
	return link.Function[len("mssql:"):], selected
}

// TestQueryWaits_SessionsOfRow checks for all views and filters that the link Sessions opens the sessions of the row
// and no others. When it cannot, because a value is not known or Session History cannot select it, it opens none.
func TestQueryWaits_SessionsOfRow(t *testing.T) {
	random := rand.New(rand.NewPCG(3, 4))
	pick := func(values ...string) string { return values[random.IntN(len(values))] }
	h := newWaitsHistory(t)
	stored := make(map[string]sessionhistory.Session)
	for at := 10; at <= 60; at += 10 {
		var sessions []sessionhistory.Session
		for range 25 {
			s := running(100+len(stored), pick("Shop", "Shop", "Shop", "Test", ""), pick("0x01", "0x01", "0x02", ""),
				pick("", "LCK_M_S", "WRITELOG", "WAITFOR"), pick("Checkout", "Checkout", "Reports", "-", ""))
			s.Command = pick("SELECT", "UPDATE", "")
			if s.QueryHash == "" { // These never have one, but a SELECT can be without: it still waits to be compiled.
				s.Command = pick("BACKUP DATABASE", "COMMIT TRANSACTION", "SELECT", "")
			}
			s.Host, s.Login = pick("web-1", "web-2", ""), pick("shop", "report", "")
			stored[strconv.Itoa(s.ID)] = s
			sessions = append(sessions, s)
		}
		h.sample(at-10, at, 0, sessions...)
	}
	queryOf := func(s sessionhistory.Session) sessionhistory.QueryID {
		query := sessionhistory.QueryID{
			Database: s.Database,
			Hash:     s.QueryHash,
		}
		if query.Hash == "" {
			query.Command = s.Command
		}
		return query
	}
	// known reports whether all values of a query are known, and no other query has them.
	known := func(q sessionhistory.QueryID) bool {
		if q.Hash != "" {
			return q.Database != ""
		}
		for _, s := range stored {
			if s.QueryHash != "" && s.Database == q.Database && s.Command == q.Command {
				return false
			}
		}
		return q.Database != "" && q.Command != ""
	}
	values := map[string]func(sessionhistory.Session) string{
		"application": func(s sessionhistory.Session) string { return s.Application },
		"host":        func(s sessionhistory.Session) string { return s.Host },
		"login":       func(s sessionhistory.Session) string { return s.Login },
		"database":    func(s sessionhistory.Session) string { return s.Database },
	}

	query := func(database, hash, command string) *sessionhistory.QueryID {
		return &sessionhistory.QueryID{
			Database: database,
			Hash:     hash,
			Command:  command,
		}
	}
	application := func(name string) *string { return &name }
	filters := map[string]queryWaitsFilter{
		"none":                                  {},
		"query":                                 {query: query("Shop", "0x01", "")},
		"query without a database":              {query: query("", "0x01", "")},
		"query without a hash":                  {query: query("Shop", "", "BACKUP DATABASE")},
		"query without a hash and a database":   {query: query("", "", "BACKUP DATABASE")},
		"query without a hash, others have one": {query: query("Shop", "", "SELECT")},
		"query that is not known":               {query: query("Shop", "", "")},
		"application":                           {application: application("Checkout")},
		"application named like no value":       {application: application("-")},
		"unnamed application":                   {application: application("")},
		"query and application":                 {query: query("Shop", "0x01", ""), application: application("Checkout")},
		"query and unnamed application":         {query: query("Shop", "0x01", ""), application: application("")},
	}
	opened := make(map[string][]string) // by selections, because many rows open the same
	open := func(method string, selected map[string]string) []string {
		require.Equal(t, sessionHistoryMethodID, method)
		key := fmt.Sprint(selected)
		if _, ok := opened[key]; !ok {
			opened[key], _ = storedSessions(t, h.callMethod(method, 0, 60, selected))
		}
		return opened[key]
	}

	complete, unknown := 0, 0
	for name, filter := range filters {
		for _, view := range queryWaitsViews {
			selections := map[string]string{paramServer: "prod", paramQueryWaitsView: view.id}
			if filter.query != nil {
				selections[paramQueryWaitsQuery] = queryOptionID(*filter.query)
			}
			if filter.application != nil {
				selections[paramQueryWaitsApplication] = valueOptionID(*filter.application)
			}
			response := h.call(0, 60, selections)
			rows := rowsByColumn(t, response)
			require.NotEmpty(t, rows, "%s, %s", view.id, name)
			value := values[view.id]
			if value == nil && view.id != queryWaitsByQuery && filter.query == nil {
				assert.NotContains(t, linkNames(response), "Sessions", "Session History cannot select what a request did")
				continue
			}
			for _, row := range rows {
				id := row["Row ID"].(string)
				var want []string
				selectable := true
				for session, s := range stored {
					switch {
					case filter.query != nil && *filter.query != queryOf(s),
						filter.application != nil && *filter.application != s.Application,
						view.id == queryWaitsByQuery && queryOptionID(queryOf(s)) != id,
						value != nil && valueOptionID(value(s)) != id:
						continue
					}
					want = append(want, session)
					if view.id == queryWaitsByQuery || filter.query != nil {
						selectable = selectable && known(queryOf(s))
					}
					if value != nil {
						selectable = selectable && value(s) != ""
					}
					if filter.application != nil {
						selectable = selectable && s.Application != ""
					}
				}
				if selectable {
					complete++
				} else {
					unknown++
					want = nil
				}
				slices.Sort(want)
				method, selected := rowLinkTarget(response, "Sessions", row, selections)
				assert.Equal(t, want, open(method, selected), "%s, %s: %v selects %v", view.id, name, row[view.name], selected)

				if view.id == queryWaitsByQuery {
					method, selected := rowLinkTarget(response, "Waits of This Query", row, selections)
					var total int64
					for _, wait := range rowsByColumn(t, h.callMethod(method, 0, 60, selected)) {
						total += wait["Total Time"].(int64)
					}
					assert.Equal(t, row["Total Time"], total, "%s: %v selects %v", name, row[view.name], selected)
				}
			}
		}
	}
	assert.Greater(t, complete, 50)
	assert.Greater(t, unknown, 50)
}
