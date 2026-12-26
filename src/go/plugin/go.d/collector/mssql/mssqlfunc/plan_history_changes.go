// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"database/sql"
	"slices"
	"time"
)

// planRuns has the runs of a query with one plan in one interval of Query Store, 1 hour by default. A run belongs to
// the interval in which it ended. Something is known about the start of two of the runs.
type planRuns struct {
	interval int64
	shape    string // tells different plans apart
	planID   int64

	first, last planRun
	planTotals
}

// A start belongs to the completion it was derived from. It is exact for the run
// that ended last and the earliest possible start for the run that ended first.
type planRun struct {
	start, end time.Time
}

// add merges other runs with the same plan in the same interval.
func (r *planRuns) add(other planRuns) {
	r.planID = max(r.planID, other.planID)
	// Only the fragment with the earliest completion bounds the start of that run. A long
	// execution in a later fragment may have started before the change and finished after it.
	if c := other.first.end.Compare(r.first.end); c < 0 || c == 0 && other.first.start.Before(r.first.start) {
		r.first = other.first
	}
	// The latest start tells the most about the use of a plan. A slower run can end later than that one. When two runs
	// have the same start, the earlier end shows first that the plan is in use.
	if c := other.last.start.Compare(r.last.start); c > 0 || c == 0 && other.last.end.Before(r.last.end) {
		r.last = other.last
	}
	r.planTotals.add(other.planTotals)
}

// planUse is the time from the first run of a query with a plan until the query runs with another plan. A planChange
// has sums of them.
type planUse struct {
	shape    string
	planID   int64     // the highest one, when several plans have the same shape
	firstEnd time.Time // when the first recorded run ended, not set in a sum
	mixed    bool      // Some runs are not counted, because they can belong to another use of the plan.
	planTotals
}

func (u *planUse) add(other planUse) {
	u.planID = max(u.planID, other.planID)
	u.mixed = u.mixed || other.mixed
	u.planTotals.add(other.planTotals)
}

// planChange is one or more changes of a query from one plan to another.
type planChange struct {
	database string
	queryID  int64
	changedQuery
	changes  int64
	last     time.Time // when the first run after the latest change ended
	old, new planUse   // the uses before and after the changes, added up
}

// changedQuery tells what a query is. It is read only for the best changes.
type changedQuery struct {
	statementID int64  // group of queries with the same hash and full SQL text
	hash        string // empty until the query is read
	query       planQueryText
	procedure   string
}

func (c planChange) statement() queryStoreStatement {
	return queryStoreStatement{
		database: c.database,
		queryID:  c.queryID,
	}
}

func (c planChange) mixed() bool { return c.old.mixed || c.new.mixed }

func (c planChange) extraCPU() sql.Null[float64]   { return c.extra(c.old.cpu, c.new.cpu) }
func (c planChange) extraTime() sql.Null[float64]  { return c.extra(c.old.duration, c.new.duration) }
func (c planChange) extraReads() sql.Null[float64] { return c.extra(c.old.reads, c.new.reads) }

// extra tells how much more all runs with the new plan needed than the same number of runs with the old plan. The
// arguments are the totals of the runs with each plan.
func (c planChange) extra(oldTotal, newTotal float64) sql.Null[float64] {
	if c.old.runs == 0 || c.new.runs == 0 {
		return sql.Null[float64]{}
	}
	return sql.Null[float64]{
		V:     newTotal - oldTotal/float64(c.old.runs)*float64(c.new.runs),
		Valid: true,
	}
}

// findPlanChanges sorts and compacts one query's runs in place and sums changes for each pair of plans.
// The first completion with the new plan must fall in [after, before). The statistics cover the whole
// use of both plans, including runs outside the timeframe.
func findPlanChanges(runs []planRuns, after, before time.Time) []planChange {
	var changes []planChange
	indexes := make(map[[2]string]int)
	uses := planUses(runs)
	for i := 1; i < len(uses); i++ {
		old, next := uses[i-1], uses[i]
		if next.firstEnd.Before(after) || !next.firstEnd.Before(before) {
			continue
		}
		pair := [2]string{old.shape, next.shape}
		index, ok := indexes[pair]
		if !ok {
			index = len(changes)
			indexes[pair] = index
			changes = append(changes, planChange{
				old: planUse{
					shape: old.shape,
				},
				new: planUse{
					shape: next.shape,
				},
			})
		}
		c := &changes[index]
		c.changes++
		if next.firstEnd.After(c.last) {
			c.last = next.firstEnd
		}
		c.old.add(old)
		c.new.add(next)
	}
	return changes
}

// planUses divides the runs of a query into uses of its plans, in the order of time.
//
// Query Store has no record of a plan change, so the runs have to show it. A plan with fewer runs than the other can be
// the new one: it may run less often because it is slow.
//
// A plan came back when a run with it started after a run with another plan had ended. It is not enough that the run
// ended later. When a plan changes, some runs with the old plan are still under way, and can end after the first runs
// with the new plan, also in a later interval. They still belong to the old use. A run that started at the very moment
// when the other one ended proves nothing.
//
// Query Store does not tell everything:
//   - For each plan and interval, it shows when the run that ended last started. For the run that ended first, only the
//     earliest possible start is known. A plan can come back without a start that shows it. Then its two uses are one.
//   - When the first and the last run of an interval belong to different uses, nothing tells how many of the runs belong
//     to which. They count for neither, and both uses are mixed.
//   - A run that ends after its plan came back counts for the new use, also when it started in the old one.
//   - When the first runs with two plans overlap, the order of these two can be wrong.
func planUses(runs []planRuns) []planUse {
	runs = mergePlanRuns(runs)

	// A late completion from an older use cannot establish a return. Only the current
	// use can do so, and its first completion must strictly precede the returning start.
	var uses []planUse
	latest := make(map[string]int)
	for _, p := range planObservations(runs) {
		i := p.point / 2
		r := &runs[i]
		run := r.first
		first := p.point%2 == 0
		if !first {
			run = r.last
		}
		previous, seen := latest[r.shape]
		use := previous
		current := len(uses) - 1
		if !seen || use != current && uses[current].firstEnd.Before(run.start) {
			use = len(uses)
			uses = append(uses, planUse{
				shape:    r.shape,
				firstEnd: run.end,
			})
			latest[r.shape] = use
		}
		uses[use].planID = max(uses[use].planID, r.planID)
		if first {
			continue
		}
		// Observations of one shape stay in interval order, first then last.
		// At the last observation, previous is the use of this interval's first.
		if previous == use {
			uses[use].planTotals.add(r.planTotals)
		} else {
			uses[previous].mixed, uses[use].mixed = true, true
		}
	}
	return uses
}

type planObservation struct {
	at    time.Time
	point int // 2*i for the first run of runs[i], 2*i+1 for the last
}

// planObservations orders evidence across plans. A plan was in use by its first completion
// or the exact start of its last run, whichever came first. The lower bound on the first
// start can be far too early to use for ordering.
func planObservations(runs []planRuns) []planObservation {
	points := make([]planObservation, 0, 2*len(runs))
	previous := make(map[string]time.Time)
	for i, r := range runs {
		// A long execution can finish in a later interval after its plan has returned.
		// Keep it with that use, but retain its actual start for deciding returns.
		last := r.last.start
		if prev := previous[r.shape]; last.Before(prev) {
			last = prev
		}
		previous[r.shape] = last
		first := r.first.end
		if last.Before(first) {
			first = last
		}
		points = append(points, planObservation{first, 2 * i}, planObservation{last, 2*i + 1})
	}
	slices.SortFunc(points, func(a, b planObservation) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.point, b.point))
	})
	return points
}

// mergePlanRuns returns the runs in the order of the intervals, one element for each plan in an interval. Query Store
// has several rows for them, for example for runs that failed and for runs that it has not written to disk yet.
func mergePlanRuns(runs []planRuns) []planRuns {
	slices.SortFunc(runs, func(a, b planRuns) int {
		return cmp.Or(cmp.Compare(a.interval, b.interval), cmp.Compare(a.shape, b.shape))
	})
	merged := runs[:0]
	for _, r := range runs {
		if n := len(merged); n > 0 && merged[n-1].interval == r.interval && merged[n-1].shape == r.shape {
			merged[n-1].add(r)
		} else {
			merged = append(merged, r)
		}
	}
	return merged
}
