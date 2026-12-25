// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// madeUpRuns are the runs with one plan in one interval, in milliseconds since the start of the interval.
type madeUpRuns struct {
	plan         string
	interval     int
	first, last  int // when the first and the last run ended
	lastDuration float64
	count        int
	duration     float64 // average
	longest      float64 // the longer one of lastDuration and duration when 0
}

var madeUpStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// madeUpRows returns a row of Query Store for each element. The plan IDs count up from 1.
func madeUpRows(runs []madeUpRuns) []planRuns {
	milliseconds := func(n float64) time.Duration { return time.Duration(n * float64(time.Millisecond)) }
	rows := make([]planRuns, len(runs))
	for i, r := range runs {
		interval := madeUpStart.Add(time.Duration(r.interval) * time.Hour)
		first, last := interval.Add(milliseconds(float64(r.first))), interval.Add(milliseconds(float64(r.last)))
		count := float64(r.count)
		rows[i] = planRuns{
			interval: int64(r.interval),
			shape:    r.plan,
			planID:   int64(i + 1),
			first:    planRun{start: first.Add(-milliseconds(max(r.lastDuration, r.duration, r.longest))), end: first},
			last:     planRun{start: last.Add(-milliseconds(r.lastDuration)), end: last},
			planTotals: planTotals{
				runs:     int64(r.count),
				duration: r.duration * count,
				cpu:      count,
				reads:    2 * count,
				rows:     3 * count,
			},
		}
	}
	return rows
}

func TestFindPlanChanges(t *testing.T) {
	type testCase struct {
		runs []madeUpRuns
		want []string // in the order of the first change
	}
	tests := map[string]testCase{
		"return within a window": {
			runs: []madeUpRuns{
				{"A", 1, 60000, 300000, 120000, 2, 60001, 0},
				// A slower overlapping run in another stats row finished later but started before B.
				{"A", 1, 330000, 330000, 240000, 1, 240000, 0},
				{"B", 1, 120000, 120000, 1, 1, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 0 runs -, 1 runs 1.00 ms, extra -, mixed",
				"B > A, 1 times, 1 runs 1.00 ms, 0 runs -, extra -, mixed",
			},
		},
		"one change within an interval": {
			runs: []madeUpRuns{
				{"A", 1, 0, 100, 2, 3, 2, 0},
				{"B", 1, 200, 300, 10, 5, 10, 0},
			},
			want: []string{"A > B, 1 times, 3 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00"},
		},
		"a slow new plan runs less often": {
			runs: []madeUpRuns{
				{"A", 1, 0, 3000, 1, 2400, 1, 0},
				{"B", 1, 3100, 9000, 100, 50, 100, 0},
			},
			want: []string{"A > B, 1 times, 2400 runs 1.00 ms, 50 runs 100.00 ms, extra 4950.00"},
		},
		"a run with the old plan ends after the change": {
			runs: []madeUpRuns{
				{"A", 1, 0, 250, 100, 1000, 2, 0},
				{"B", 1, 200, 900, 10, 5, 10, 0},
			},
			want: []string{"A > B, 1 times, 1000 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00"},
		},
		"the old plan comes back within an interval": {
			runs: []madeUpRuns{
				{"A", 1, 0, 800, 1, 6, 1, 0},
				{"B", 1, 457, 483, 10, 3, 10, 0},
			},
			want: []string{
				"A > B, 1 times, 0 runs -, 3 runs 10.00 ms, extra -, mixed",
				"B > A, 1 times, 3 runs 10.00 ms, 0 runs -, extra -, mixed",
			},
		},
		"the old plan comes back and stays": {
			runs: []madeUpRuns{
				{"A", 1, 0, 800, 1, 100, 1, 0},
				{"A", 2, 0, 800, 1, 6, 50, 0},
				{"B", 2, 457, 483, 10, 3, 10, 0},
				{"A", 3, 0, 800, 1, 100, 2, 0},
			},
			want: []string{
				"A > B, 1 times, 100 runs 1.00 ms, 3 runs 10.00 ms, extra 27.00, mixed",
				"B > A, 1 times, 3 runs 10.00 ms, 100 runs 2.00 ms, extra -800.00, mixed",
			},
		},
		"one run with the old plan after the change": {
			runs: []madeUpRuns{
				{"A", 1, 0, 800, 1, 100, 1, 0},
				{"A", 2, 0, 250, 1, 21, 1, 0},
				{"B", 2, 200, 900, 10, 5, 10, 0},
				{"B", 3, 0, 800, 10, 100, 10, 0},
			},
			want: []string{
				"A > B, 2 times, 100 runs 1.00 ms, 100 runs 10.00 ms, extra 900.00, mixed",
				"B > A, 1 times, 0 runs -, 0 runs -, extra -, mixed",
			},
		},
		"both plans come back within an interval": {
			runs: []madeUpRuns{
				{"A", 1, 0, 500, 1, 50, 1, 0},
				{"B", 1, 100, 900, 10, 50, 10, 0},
			},
			want: []string{
				"A > B, 2 times, 0 runs -, 0 runs -, extra -, mixed",
				"B > A, 1 times, 0 runs -, 0 runs -, extra -, mixed",
			},
		},
		"extra time agrees with the averages": {
			runs: []madeUpRuns{
				{"A", 1, 0, 100, 1, 100, 1, 0},
				{"B", 2, 0, 0, 10, 1, 10, 0},
				{"A", 3, 0, 0, 100, 1, 100, 0},
				{"B", 4, 0, 100, 10, 100, 10, 0},
			},
			want: []string{
				"A > B, 2 times, 101 runs 1.98 ms, 101 runs 10.00 ms, extra 810.00",
				"B > A, 1 times, 1 runs 10.00 ms, 1 runs 100.00 ms, extra 90.00",
			},
		},
		"a run of 30 days": {
			runs: []madeUpRuns{
				{"A", 1, 0, 100, 30 * 24 * 3600 * 1000, 2, 1, 0},
				{"B", 1, 200, 300, 1, 2, 3, 0},
			},
			want: []string{"A > B, 1 times, 2 runs 1.00 ms, 2 runs 3.00 ms, extra 4.00"},
		},
		"the first run ends after the runs with the next plan": {
			runs: []madeUpRuns{
				{"A", 1, 3000, 3000, 3000, 1, 3000, 0},
				{"B", 1, 100, 2000, 1, 50, 1, 0},
			},
			want: []string{"A > B, 1 times, 1 runs 3000.00 ms, 50 runs 1.00 ms, extra -149950.00"},
		},
		"a run with the old plan ends in the next interval": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"A", 2, 50, 50, 200, 1, 200, 0},
			},
			want: []string{"A > B, 1 times, 1001 runs 1.20 ms, 5 runs 10.00 ms, extra 44.01"},
		},
		"a run with the old plan ends in the next interval among runs with the new plan": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"A", 2, 50, 50, 200, 1, 200, 0},
				{"B", 2, 60, 900000, 10, 1000, 10, 0},
			},
			want: []string{"A > B, 1 times, 1001 runs 1.20 ms, 1005 runs 10.00 ms, extra 8845.20"},
		},
		"a run with the old plan ends among runs with the new plan": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3500050, 200, 1001, 1.2, 0},
				{"B", 1, 3499900, 3599950, 10, 1005, 10, 0},
			},
			want: []string{"A > B, 1 times, 1001 runs 1.20 ms, 1005 runs 10.00 ms, extra 8844.00"},
		},
		"a run with the old plan ends three intervals later": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"B", 2, 0, 3000000, 10, 5, 10, 0},
				{"B", 3, 0, 3000000, 10, 5, 10, 0},
				{"A", 4, 100, 100, 7200250, 1, 7200250, 0},
				{"B", 4, 200, 3000000, 10, 5, 10, 0},
			},
			want: []string{"A > B, 1 times, 1001 runs 7194.06 ms, 20 runs 10.00 ms, extra -143681.12"},
		},
		"the old plan comes back in the next interval": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"A", 2, 300, 900000, 1, 100, 2, 0},
			},
			want: []string{
				"A > B, 1 times, 1000 runs 1.00 ms, 5 runs 10.00 ms, extra 45.00",
				"B > A, 1 times, 5 runs 10.00 ms, 100 runs 2.00 ms, extra -800.00",
			},
		},
		"a run with the old plan ends in the interval in which the plan comes back": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"A", 2, 50, 50, 200, 1, 200, 0},
				{"B", 2, 60, 400000, 10, 50, 10, 0},
				{"A", 2, 800000, 900000, 1, 100, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 1000 runs 1.00 ms, 55 runs 10.00 ms, extra 495.00, mixed",
				"B > A, 1 times, 55 runs 10.00 ms, 0 runs -, extra -, mixed",
			},
		},
		"a run ends after the old plan came back": {
			runs: []madeUpRuns{
				{"A", 1, 0, 100, 1, 100, 1, 0},
				{"B", 2, 0, 3599950, 10, 1000, 10, 0},
				{"A", 2, 3599980, 3599990, 1, 3, 1, 0},
				{"B", 3, 20, 20, 500, 1, 500, 0},
				{"A", 3, 30, 900000, 1, 1000, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 100 runs 1.00 ms, 1001 runs 10.49 ms, extra 9499.00",
				"B > A, 1 times, 1001 runs 10.49 ms, 1003 runs 1.00 ms, extra -9517.98",
			},
		},
		"a slow run in the next interval ends after a return in a mixed interval": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599900, 1, 2, 1, 0},
				{"B", 1, 500, 500, 1, 1, 1, 0},
				// This start sorts before B unless A's observations stay in interval order.
				{"A", 2, 100, 100, 3599900, 1, 3599900, 0},
			},
			want: []string{
				"A > B, 1 times, 0 runs -, 1 runs 1.00 ms, extra -, mixed",
				"B > A, 1 times, 1 runs 1.00 ms, 1 runs 3599900.00 ms, extra 3599899.00, mixed",
			},
		},
		"the first run with the new plan starts before the last one with the old plan": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599899, 1, 1000, 1, 0},
				{"B", 2, 50, 50, 1050, 1, 1050, 0},
				{"B", 3, 0, 800, 10, 100, 10, 0},
			},
			want: []string{"A > B, 1 times, 1000 runs 1.00 ms, 101 runs 20.30 ms, extra 1949.00"},
		},
		"the longest run with the new plan is not the first one": {
			runs: []madeUpRuns{
				{"A", 1, 100, 1000, 1, 100, 1, 0},
				{"B", 1, 2000, 900000, 10, 50, 20, 5000},
			},
			want: []string{"A > B, 1 times, 100 runs 1.00 ms, 50 runs 20.00 ms, extra 950.00"},
		},
		"the old plan comes back for several intervals, perhaps with an older run in the first one": {
			runs: []madeUpRuns{
				{"A", 1, 0, 3000000, 1, 100, 1, 0},
				{"B", 2, 3000000, 3599000, 10, 100, 10, 0},
				{"A", 3, 500, 3000000, 1, 10, 1, 700000},
				{"A", 4, 0, 3000000, 1, 100, 1, 0},
				{"A", 5, 0, 3000000, 1, 100, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 100 runs 1.00 ms, 100 runs 10.00 ms, extra 900.00, mixed",
				"B > A, 1 times, 100 runs 10.00 ms, 200 runs 1.00 ms, extra -1800.00, mixed",
			},
		},
		"the old plan comes back within the third interval": {
			runs: []madeUpRuns{
				{"A", 1, 0, 3000000, 1, 100, 1, 0},
				{"A", 2, 0, 3000000, 1, 100, 1, 0},
				{"B", 3, 1000, 2000, 10, 5, 10, 0},
				{"A", 3, 900000, 1000000, 1, 7, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 200 runs 1.00 ms, 5 runs 10.00 ms, extra 45.00",
				"B > A, 1 times, 5 runs 10.00 ms, 7 runs 1.00 ms, extra -63.00",
			},
		},
		"a run of three hours starts between two runs with the other plan": {
			runs: []madeUpRuns{
				{"B", 1, 100000, 100000, 10000, 1, 10000, 0},
				{"A", 2, 50000, 50000, 3555000, 1, 3555000, 0},
				{"A", 3, 100000, 100000, 300000, 1, 300000, 0},
				{"A", 4, 200000, 200000, 10000, 1, 10000, 0},
				{"A", 5, 200000, 200000, 10000, 1, 10000, 0},
				{"B", 6, 10000, 10000, 10960000, 1, 10960000, 0},
			},
			want: []string{
				"B > A, 1 times, 1 runs 10000.00 ms, 4 runs 968750.00 ms, extra 3835000.00",
				"A > B, 1 times, 4 runs 968750.00 ms, 1 runs 10960000.00 ms, extra 9991250.00",
			},
		},
		// The run with B ended when a run with A started. The next run with A started after it in any case.
		"a run with the other plan ends when one with the old plan starts": {
			runs: []madeUpRuns{
				{"A", 1, 0, 101, 1, 2, 1, 0},
				{"B", 1, 100, 100, 10, 1, 10, 0},
				{"A", 2, 0, 100, 1, 3, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 2 runs 1.00 ms, 1 runs 10.00 ms, extra 9.00",
				"B > A, 1 times, 1 runs 10.00 ms, 3 runs 1.00 ms, extra -27.00",
			},
		},
		// Both runs of an hour started before the change that the last run with A could otherwise seem to show.
		"runs of an hour end after both plans came back": {
			runs: []madeUpRuns{
				{"A", 1, 1, 1001, 1, 2, 1, 0},
				{"B", 1, 500, 500, 1, 1, 1, 0},
				{"A", 2, 50, 300, 1, 2, 1799975.5, 3599950},
				{"B", 2, 900, 900, 3599800, 1, 3599800, 0},
			},
			want: []string{
				"A > B, 2 times, 2 runs 1799975.50 ms, 2 runs 1799900.50 ms, extra -150.00, mixed",
				"B > A, 1 times, 1 runs 1.00 ms, 2 runs 1799975.50 ms, extra 3599949.00, mixed",
			},
		},
		"a slow run from the old use ends after a proven return in another stats row": {
			runs: []madeUpRuns{
				{"A", 1, 3598000, 3598000, 1, 1, 1, 0},
				{"B", 1, 3599000, 3599000, 1, 1, 1, 0},
				{"A", 2, 100, 2000, 1, 2, 1, 0},
				{"A", 2, 200, 200, 1500, 1, 1500, 0},
			},
			want: []string{
				"A > B, 1 times, 1 runs 1.00 ms, 1 runs 1.00 ms, extra 0.00",
				"B > A, 1 times, 1 runs 1.00 ms, 3 runs 500.67 ms, extra 1499.00",
			},
		},
		"a late C completion does not prove a return from B": {
			runs: []madeUpRuns{
				{"C", 1, 1, 8, 6, 2, 3.5, 6},
				{"A", 1, 6, 21, 1, 2, 1, 0},
				{"B", 1, 25, 25, 15, 1, 15, 0},
			},
			want: []string{
				"C > A, 1 times, 2 runs 3.50 ms, 2 runs 1.00 ms, extra -5.00",
				"A > B, 1 times, 2 runs 1.00 ms, 1 runs 15.00 ms, extra 14.00",
			},
		},
		"three plans": {
			runs: []madeUpRuns{
				{"A", 1, 100, 1000, 1, 100, 1, 0},
				{"B", 1, 2000, 3000, 10, 10, 10, 0},
				{"C", 2, 1000, 2000, 20, 10, 20, 0},
				{"A", 2, 5000, 6000, 1, 50, 1, 0},
			},
			want: []string{
				"A > B, 1 times, 100 runs 1.00 ms, 10 runs 10.00 ms, extra 90.00",
				"B > C, 1 times, 10 runs 10.00 ms, 10 runs 20.00 ms, extra 100.00",
				"C > A, 1 times, 10 runs 20.00 ms, 50 runs 1.00 ms, extra -950.00",
			},
		},
		"a change before the timeframe": {
			runs: []madeUpRuns{
				{"A", -2, 0, 100, 1, 1, 1, 0},
				{"B", -1, 0, 100, 1, 1, 9, 0},
				{"B", 1, 0, 100, 1, 1, 9, 0},
			},
		},
	}

	// The relative IDs do not tell us whether the old plan ran again.
	for _, plans := range []string{"AB", "BA"} {
		old, next := plans[:1], plans[1:]
		for _, duration := range []float64{1.5, 1, 0.999} {
			q := testCase{runs: []madeUpRuns{
				{old, 1, 100, 201, duration, 2, 2, 0},
				{next, 1, 200, 501, 1, 5, 10, 0},
			}}
			if duration >= 1 {
				q.want = []string{old + " > " + next + ", 1 times, 2 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00"}
			} else {
				q.want = []string{
					old + " > " + next + ", 2 times, 0 runs -, 0 runs -, extra -, mixed",
					next + " > " + old + ", 1 times, 0 runs -, 0 runs -, extra -, mixed",
				}
			}
			tests[fmt.Sprintf("%s last duration %g ms", plans, duration)] = q
		}
		// The same with a run that ends in the next interval.
		for _, duration := range []float64{150.001, 150, 149.999} {
			q := testCase{runs: []madeUpRuns{
				{old, 1, 100, 3500000, 1, 2, 2, 0},
				{next, 1, 3599900, 3599900, 1, 5, 10, 0},
				{old, 2, 50, 50, duration, 1, duration, 0},
			}}
			if duration >= 150 {
				q.want = []string{old + " > " + next + ", 1 times, 3 runs 51.33 ms, 5 runs 10.00 ms, extra -206.67"}
			} else {
				q.want = []string{
					old + " > " + next + ", 1 times, 2 runs 2.00 ms, 5 runs 10.00 ms, extra 40.00",
					next + " > " + old + ", 1 times, 5 runs 10.00 ms, 1 runs 150.00 ms, extra 140.00",
				}
			}
			tests[fmt.Sprintf("%s last duration %g ms in the next interval", plans, duration)] = q
		}
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			rows := madeUpRows(tc.runs)
			reversed := slices.Clone(rows)
			slices.Reverse(reversed)

			changes := findPlanChanges(rows, madeUpStart, madeUpStart.Add(10*time.Hour))

			var got []string
			for _, c := range changes {
				got = append(got, describePlanChange(c))
				for _, use := range []planUse{c.old, c.new} {
					assert.Equal(t, float64(use.runs), use.cpu)
					assert.Equal(t, 2*float64(use.runs), use.reads)
					assert.Equal(t, 3*float64(use.runs), use.rows)
				}
			}
			assert.Equal(t, tc.want, got)
			again := findPlanChanges(reversed, madeUpStart, madeUpStart.Add(10*time.Hour))
			assert.Equal(t, changes, again, "rows in another order")
		})
	}
}

func TestFindPlanChanges_Timeframe(t *testing.T) {
	const minute = 60_000
	returns := []madeUpRuns{
		{"A", 1, 1 * minute, 5 * minute, 2 * minute, 2, minute, 0},
		// This run ends later, but it started before the one with the other plan ended.
		{"A", 1, 6 * minute, 6 * minute, 5 * minute, 1, 5 * minute, 0},
		{"B", 1, 2 * minute, 2 * minute, 1, 1, 1, 0},
	}
	at := func(hours, milliseconds int) time.Time {
		return madeUpStart.Add(time.Duration(hours)*time.Hour + time.Duration(milliseconds)*time.Millisecond)
	}
	always := [2]time.Time{madeUpStart, at(10, 0)}
	type found struct {
		old, new      string
		oldPlan, plan int64
		last          time.Time
	}
	for name, tc := range map[string]struct {
		runs      []madeUpRuns
		timeframe [2]time.Time
		want      []found
	}{
		"a return within an interval has the end of the run that shows it": {
			runs:      returns,
			timeframe: always,
			want: []found{
				{"A", "B", 2, 3, at(1, 2*minute)},
				{"B", "A", 3, 2, at(1, 5*minute)},
			},
		},
		"a change at the start of the timeframe": {
			runs:      returns,
			timeframe: [2]time.Time{at(1, 5*minute), at(1, 6*minute)},
			want:      []found{{"B", "A", 3, 2, at(1, 5*minute)}},
		},
		"a change at the end of the timeframe": {
			runs:      returns,
			timeframe: [2]time.Time{at(1, 3*minute), at(1, 5*minute)},
		},
		"a return in the next interval": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"A", 2, 300, 900000, 1, 100, 2, 0},
			},
			timeframe: always,
			want: []found{
				{"A", "B", 1, 2, at(1, 3599900)},
				{"B", "A", 2, 3, at(2, 300)},
			},
		},
		"a return after an older run ended in the same interval": {
			runs: []madeUpRuns{
				{"A", 1, 100, 3599000, 1, 1000, 1, 0},
				{"B", 1, 3599900, 3599950, 10, 5, 10, 0},
				{"A", 2, 50, 50, 200, 1, 200, 0},
				{"A", 2, 800000, 900000, 1, 100, 1, 0},
			},
			timeframe: always,
			want: []found{
				{"A", "B", 4, 2, at(1, 3599900)},
				{"B", "A", 2, 4, at(2, 900000)},
			},
		},
		"two runs in different rows that show a return started at the same time": {
			runs: []madeUpRuns{
				{"A", 1, 0, 600, 200, 5, 1, 0},
				{"A", 1, 0, 500, 100, 5, 1, 0},
				{"B", 1, 300, 300, 1, 1, 1, 0},
			},
			timeframe: always,
			want: []found{
				{"A", "B", 2, 3, at(1, 300)},
				{"B", "A", 3, 2, at(1, 500)},
			},
		},
		"a later fragment cannot move a proven return outside the window": {
			runs: []madeUpRuns{
				{"A", 1, 3598000, 3598000, 1, 1, 1, 0},
				{"B", 1, 3599000, 3599000, 1, 1, 1, 0},
				{"A", 2, 100, 2000, 1, 2, 1, 0},
				{"A", 2, 200, 200, 1500, 1, 1500, 0},
			},
			timeframe: [2]time.Time{at(2, 0), at(2, 1000)},
			want:      []found{{"B", "A", 2, 4, at(2, 100)}},
		},
		"the latest of several changes": {
			runs: []madeUpRuns{
				{"A", 1, 0, 0, 1, 1, 1, 0},
				{"B", 2, 0, 0, 1, 1, 1, 0},
				{"A", 3, 0, 0, 1, 1, 1, 0},
				{"B", 4, 0, 0, 1, 1, 1, 0},
				{"A", 5, 0, 0, 1, 1, 1, 0},
				{"B", 6, 0, 0, 1, 1, 1, 0},
			},
			timeframe: [2]time.Time{madeUpStart, at(5, 0)},
			want: []found{
				{"A", "B", 3, 4, at(4, 0)},
				{"B", "A", 2, 3, at(3, 0)},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var got []found
			for _, c := range findPlanChanges(madeUpRows(tc.runs), tc.timeframe[0], tc.timeframe[1]) {
				got = append(got, found{c.old.shape, c.new.shape, c.old.planID, c.new.planID, c.last})
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The earlier B run crosses the change to A. Only the next use of B can establish a return to A.
func TestFindPlanChanges_InterveningUse(t *testing.T) {
	for name, tc := range map[string]struct {
		end     int
		changes []string
	}{
		"completed before the start": {9, []string{"A > B", "B > A"}},
		"completed at the start":     {10, []string{"A > B"}},
		"still running":              {15, []string{"A > B"}},
	} {
		t.Run(name, func(t *testing.T) {
			duration := float64(tc.end - 1)
			rows := madeUpRows([]madeUpRuns{
				{"B", 1, 3599991, 3599998, 6, 2, 3.5, 6},
				{"A", 1, 3599996, 3599996, 1, 1, 1, 0},
				{"B", 2, tc.end, tc.end, duration, 1, duration, 0},
				{"A", 2, 11, 11, 1, 1, 1, 0},
			})
			start := madeUpStart.Add(2 * time.Hour)
			var got []string
			for _, c := range findPlanChanges(rows, start, start.Add(time.Hour)) {
				got = append(got, c.old.shape+" > "+c.new.shape)
			}
			assert.Equal(t, tc.changes, got)
		})
	}
}

func describePlanChange(c planChange) string {
	average := func(u planUse) string {
		if u.runs == 0 {
			return "-"
		}
		return fmt.Sprintf("%.2f ms", u.average(u.duration))
	}
	extra := "-"
	if e := c.extraTime(); e.Valid {
		extra = fmt.Sprintf("%.2f", e.V)
	}
	text := fmt.Sprintf(
		"%s > %s, %d times, %d runs %s, %d runs %s, extra %s",
		c.old.shape,
		c.new.shape,
		c.changes,
		c.old.runs,
		average(c.old),
		c.new.runs,
		average(c.new),
		extra,
	)
	if c.mixed() {
		text += ", mixed"
	}
	return text
}
