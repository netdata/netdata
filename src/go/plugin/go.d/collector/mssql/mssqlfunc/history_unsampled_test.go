// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
)

// gapReasons returns the reasons in the column Gaps of a row, one for each time.
func gapReasons(row map[string]any) []string {
	var reasons []string
	for line := range strings.Lines(row["Gaps"].(string)) {
		_, reason, _ := strings.Cut(strings.TrimSpace(line), " UTC: ")
		reasons = append(reasons, reason)
	}
	return reasons
}

func TestMissingShare(t *testing.T) {
	const whole = 7 * 24 * time.Hour
	for missing := time.Second; missing < whole; missing += 7 * time.Minute {
		share := missingShare(missing, whole)
		assert.NotEqual(t, "0%", share, "a part is missing: %s", missing)
		assert.NotEqual(t, "100%", share, "a part is recorded: %s", whole-missing)
	}
	tests := map[string]struct {
		missing, timeframe time.Duration
		want               string
	}{
		"a single failed sample":    {10 * time.Second, 24 * time.Hour, "<1%"},
		"a single good sample":      {whole - 10*time.Second, whole, ">99%"},
		"all":                       {time.Hour, time.Hour, "100%"},
		"a timeframe without times": {0, 0, "100%"},
		"between":                   {364 * time.Second, 15 * time.Minute, "40%"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, missingShare(test.missing, test.timeframe))
		})
	}
}

func TestUnsampledRows(t *testing.T) {
	type part struct {
		from, to     int
		text         string
		missingHeads bool
		reported     bool
	}
	type sample struct{ from, to int }
	type row struct {
		name        string
		first, last int
		note        []string // parts of it
	}
	const down, cut = "the server was down", "the row limit cut the sample"
	tests := map[string]struct {
		parts   []part
		samples []sample
		want    []row
	}{
		"all is known": {
			samples: []sample{{0, 100}},
		},
		"nothing is known": {
			parts: []part{{from: 0, to: 100, text: down}},
			want:  []row{{"100% not recorded", 0, 100, []string{"1m40s", down}}},
		},
		"the reason with the most time": {
			parts: []part{
				{from: 0, to: 10, text: "one"},
				{from: 20, to: 35, text: "two"},
				{from: 50, to: 58, text: "one"},
			},
			samples: []sample{{10, 20}, {35, 50}, {58, 100}},
			want:    []row{{"33% not recorded", 0, 58, []string{"33s", "3 parts", "18s of it: one"}}},
		},
		"parts that overlap count once": {
			parts: []part{
				{from: 0, to: 40, text: down},
				{from: 10, to: 20, text: down},
				{from: 30, to: 50, text: down},
			},
			samples: []sample{{50, 100}},
			want:    []row{{"50% not recorded", 0, 50, []string{"50s", down}}},
		},
		"time with samples from reports is recorded": {
			parts:   []part{{from: 0, to: 100, text: down}},
			samples: []sample{{20, 30}, {60, 70}},
			want:    []row{{"80% not recorded", 0, 100, []string{"1m20s", down}}},
		},
		"the sample that ends the gap is recorded": {
			parts:   []part{{from: 0, to: 50, text: down}},
			samples: []sample{{40, 50}, {50, 100}},
			want:    []row{{"40% not recorded", 0, 50, []string{"40s", down}}},
		},
		"reports for the whole time can still miss waits": {
			parts:   []part{{from: 20, to: 40, text: down}},
			samples: []sample{{0, 20}, {20, 40}, {40, 100}},
			want:    []row{{"<1% not recorded", 20, 40, []string{down}}},
		},
		"blockers are missing": {
			parts: []part{
				{from: 20, to: 30, text: cut, missingHeads: true},
				{from: 50, to: 60, text: cut, missingHeads: true},
			},
			samples: []sample{{0, 100}},
			want:    []row{{"Blockers missing", 20, 60, []string{"20s", "2 parts", cut, "order"}}},
		},
		"both": {
			parts:   []part{{from: 0, to: 20, text: down}, {from: 20, to: 30, text: cut, missingHeads: true}},
			samples: []sample{{20, 30}, {30, 100}},
			want: []row{
				{"20% not recorded", 0, 20, []string{"20s", down}},
				{"Blockers missing", 20, 30, []string{"10s", cut, "order"}},
			},
		},
		"a report in a gap lacks blockers": {
			parts:   []part{{from: 0, to: 60, text: down}, {from: 30, to: 40, text: cut, missingHeads: true}},
			samples: []sample{{20, 30}, {30, 40}, {40, 50}, {60, 100}},
			want: []row{
				{"30% not recorded", 0, 60, []string{"30s", down}},
				{"Blockers missing", 30, 40, []string{"10s", cut, "order"}},
			},
		},
		"the longest part ends last": {
			parts:   []part{{from: 0, to: 60, text: down}, {from: 10, to: 20, text: down}},
			samples: []sample{{60, 100}},
			want:    []row{{"60% not recorded", 0, 60, []string{"1m0s"}}},
		},
		"SQL Server reported waits for a part": {
			parts:   []part{{from: 0, to: 20, text: down, reported: true}, {from: 30, to: 40, text: down}},
			samples: []sample{{20, 30}, {40, 100}},
			want:    []row{{"30% not recorded", 0, 40, []string{"30s", "2 parts", down, blockingHistoryName(t)}}},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			start := time.Now().Truncate(time.Hour)
			at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
			var parts []sessionhistory.Unsampled
			for _, p := range test.parts {
				parts = append(parts, sessionhistory.Unsampled{
					From:         at(p.from),
					To:           at(p.to),
					Text:         p.text,
					MissingHeads: p.missingHeads,
					Reported:     p.reported,
				})
			}
			var samples []sessionhistory.SampledPart
			for _, s := range test.samples {
				samples = append(samples, sessionhistory.SampledPart{
					From: at(s.from),
					To:   at(s.to),
				})
			}

			const without = "what this Function reads"
			got := unsampledRows(parts, samples, at(0), at(100), without)
			require.Len(t, got, len(test.want))
			for i, want := range test.want {
				assert.Equal(t, want.name, got[i].name)
				assert.Equal(t, at(want.first), got[i].first)
				assert.Equal(t, at(want.last), got[i].last)
				assert.Equal(t, got[i].id == unsampledRowID, strings.Contains(got[i].note, without))
				for _, text := range want.note {
					assert.Contains(t, got[i].note, text)
				}
			}
		})
	}
}

func blockingHistoryName(t *testing.T) string {
	t.Helper()
	name := blockingHistoryFunctionConfig().Name
	require.NotEmpty(t, name)
	return name
}

// TestMissingTime_MatchesCount compares the result with a count of each single second.
func TestMissingTime_MatchesCount(t *testing.T) {
	const seconds = 200
	start := time.Now().Truncate(time.Hour)
	at := func(second int) time.Time { return start.Add(time.Duration(second) * time.Second) }
	for range 200 {
		var sampled, counted [seconds]bool
		var samples []sessionhistory.SampledPart
		for second := rand.IntN(20); second < seconds; second += rand.IntN(20) {
			from := second
			second = min(second+1+rand.IntN(15), seconds)
			samples = append(samples, sessionhistory.SampledPart{
				From: at(from),
				To:   at(second),
			})
			for i := from; i < second; i++ {
				sampled[i] = true
			}
		}
		var parts []sessionhistory.Unsampled
		for range rand.IntN(6) {
			from := rand.IntN(seconds)
			parts = append(parts, sessionhistory.Unsampled{
				From: at(from),
				To:   at(from + rand.IntN(seconds-from+1)),
			})
		}
		slices.SortFunc(parts, func(a, b sessionhistory.Unsampled) int { return a.From.Compare(b.From) })

		want := make([]time.Duration, len(parts))
		for i, part := range parts {
			for second := range seconds {
				if counted[second] || at(second).Before(part.From) || !at(second).Before(part.To) {
					continue
				}
				counted[second] = true
				if !sampled[second] {
					want[i] += time.Second
				}
			}
		}
		require.Equal(t, want, missingTime(parts, samples), "parts %v, samples %v", parts, samples)
	}
}

func TestUnsampledRows_ListsLongestGaps(t *testing.T) {
	start := time.Now().Truncate(time.Hour)
	const gaps = gapsListed + 20
	var parts []sessionhistory.Unsampled
	for i := range gaps { // the later, the longer
		from := start.Add(time.Duration(i) * time.Minute)
		parts = append(parts, sessionhistory.Unsampled{
			From: from,
			To:   from.Add(time.Duration(10+i) * time.Second),
			Text: "down",
		})
	}
	rows := unsampledRows(parts, nil, start, start.Add(gaps*time.Minute), "samples")
	require.Len(t, rows, 1)
	assert.Equal(t, parts[0].From, rows[0].first)
	assert.Equal(t, parts[gaps-1].To, rows[0].last)

	lines := strings.Split(rows[0].gaps, "\n")
	require.Len(t, lines, gapsListed+1)
	for i, part := range parts[gaps-gapsListed:] {
		assert.True(t, strings.HasPrefix(lines[i], part.From.UTC().Format(time.DateTime)), lines[i])
		assert.Equal(t, 1, strings.Count(lines[i], part.From.UTC().Format(time.DateOnly)), "the same day only once")
	}
	assert.Contains(t, lines[gapsListed], "20 more")
	assert.Contains(t, lines[gapsListed], "6m30s") // 10 to 29 seconds

	// The list shows from when to when, so a long gap counts as long, also when reports fill most of it.
	long := parts[gaps-1]
	reports := []sessionhistory.SampledPart{{
		From: long.From,
		To:   long.To.Add(-time.Second),
	}}
	rows = unsampledRows(parts, reports, start, start.Add(gaps*time.Minute), "samples")
	assert.Contains(t, rows[0].gaps, long.From.UTC().Format(time.DateTime))

	rows = unsampledRows(parts[:gapsListed], nil, start, start.Add(time.Hour), "samples")
	assert.Len(t, strings.Split(rows[0].gaps, "\n"), gapsListed, "no line for the rest")
}

// On the first day most of the timeframe is before the first sample. Both Functions tell the same.
func TestHistory_FirstDay(t *testing.T) {
	h := newWaitsHistory(t)
	const day = 24 * 60 * 60
	h.start = h.start.Add(-day * time.Second)
	for at := day - 600; at <= day; at += 10 {
		h.sample(at-10, at, 0, running(51, "Shop", "0x01", "", "Checkout"))
	}
	first := h.start.Add((day - 600) * time.Second)
	from := first.Add(-30 * day * time.Second)
	require.NoError(t, h.recorder.AddGap(t.Context(), sessionhistory.Gap{
		Time:       first,
		From:       from,
		To:         first,
		ServerFrom: from,
		ServerTo:   first,
		Result:     sessionhistory.GapOpen,
	}))

	responses := map[string]*funcapi.FunctionResponse{
		"Query":                h.call(0, day, nil),
		"Blocker":              h.blocking(0, day, nil),
		"Blocking Application": h.blocking(0, day, map[string]string{paramBlockingView: blockingByApplication}),
	}
	for column, response := range responses {
		require.Equal(t, 200, response.Status, response.Message)
		var names []any
		for _, row := range rowsByColumn(t, response) {
			if row["Row ID"] == unsampledRowID {
				names = append(names, row[column])
				assert.Contains(t, row["Note"], "23h 50m", column)
				assert.Contains(t, row["Gaps"], h.start.UTC().Format(time.DateOnly), column)
				assert.Contains(t, row["Gaps"], first.UTC().Format(time.DateOnly), column)
			}
		}
		assert.Equal(t, []any{">99% not recorded"}, names, column)
	}
}
