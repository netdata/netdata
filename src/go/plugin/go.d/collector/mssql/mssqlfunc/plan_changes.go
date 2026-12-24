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

	// The run that ended first. It took at most as long as the longest run, so this is its earliest possible start.
	firstStart, firstEnd time.Time
	// The run that ended last. Its start is exact.
	lastStart, lastEnd time.Time

	planTotals
}

// add merges other runs with the same plan in the same interval.
func (r *planRuns) add(other planRuns) {
	r.planID = max(r.planID, other.planID)
	if other.firstStart.Before(r.firstStart) {
		r.firstStart = other.firstStart
	}
	if other.firstEnd.Before(r.firstEnd) {
		r.firstEnd = other.firstEnd
	}
	// The latest start tells the most about the use of a plan. A slower run can end later than that one. When two runs
	// have the same start, the earlier end shows first that the plan is in use.
	if c := other.lastStart.Compare(r.lastStart); c > 0 || c == 0 && other.lastEnd.Before(r.lastEnd) {
		r.lastStart, r.lastEnd = other.lastStart, other.lastEnd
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
	database  string
	queryID   int64
	hash      string
	query     planQueryText
	procedure string
	changes   int64
	last      time.Time // when the first run after the latest change ended
	old, new  planUse   // the uses before and after the changes, added up
}

func (c planChange) mixed() bool { return c.old.mixed || c.new.mixed }

// extra tells how much longer the runs with the new plan took than the same number of runs with the old plan, in
// milliseconds.
func (c planChange) extra() sql.Null[float64] {
	if c.old.runs == 0 || c.new.runs == 0 {
		return sql.Null[float64]{}
	}
	return sql.Null[float64]{
		V:     c.new.duration - c.old.duration/float64(c.old.runs)*float64(c.new.runs),
		Valid: true,
	}
}

// findPlanChanges returns the plan changes of one query, added up for each pair of plans. runs are all its runs in
// Query Store, in any order. A change belongs to the timeframe when the first run after it ended at after or later, and
// earlier than before. The statistics cover the whole use of both plans, not only the part inside the timeframe.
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
				old: planUse{shape: old.shape},
				new: planUse{shape: next.shape},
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
	ends := newPlanEnds(runs)

	// Divide the runs of each plan where a run with another plan ended.
	type part struct {
		shape    string
		inUse    time.Time // a time when the plan was surely in use
		otherEnd time.Time // when the first run with another plan ended after the start of this part, zero when none did
		use      int       // index of the use that it belongs to
	}
	var parts []*part
	latest := make(map[string]*part)
	partOf := func(shape string, start, inUse time.Time) *part {
		p := latest[shape]
		if p == nil || !p.otherEnd.IsZero() && p.otherEnd.Before(start) {
			p = &part{
				shape:    shape,
				inUse:    inUse,
				otherEnd: ends.nextOther(shape, start),
			}
			latest[shape] = p
			parts = append(parts, p)
		}
		return p
	}
	first, last := make([]*part, len(runs)), make([]*part, len(runs))
	for i, r := range runs {
		// The start of the first run can be too early, but at its end the plan was in use.
		inUse := r.firstEnd
		if r.lastStart.Before(inUse) {
			inUse = r.lastStart
		}
		first[i] = partOf(r.shape, r.firstStart, inUse)
		last[i] = partOf(r.shape, r.lastStart, r.lastStart)
	}

	// Put the parts of all plans in order. Parts of a plan without another plan in between are one use.
	slices.SortFunc(parts, func(a, b *part) int {
		return cmp.Or(a.inUse.Compare(b.inUse), cmp.Compare(a.shape, b.shape))
	})
	var uses []planUse
	for i, p := range parts {
		if i == 0 || parts[i-1].shape != p.shape {
			uses = append(uses, planUse{
				shape: p.shape,
			})
		}
		p.use = len(uses) - 1
	}

	for i, r := range runs {
		from, to := &uses[first[i].use], &uses[last[i].use]
		from.sawRun(r.planID, r.firstEnd)
		to.sawRun(r.planID, r.lastEnd)
		if from == to {
			from.planTotals.add(r.planTotals)
		} else {
			from.mixed, to.mixed = true, true
		}
	}
	return uses
}

func (u *planUse) sawRun(planID int64, end time.Time) {
	u.planID = max(u.planID, planID)
	if u.firstEnd.IsZero() || end.Before(u.firstEnd) {
		u.firstEnd = end
	}
}

// mergePlanRuns returns the runs in the order of the intervals, one element for each plan in an interval. Query Store
// has several rows for them, for example for runs that failed and for runs that it has not written to disk yet.
func mergePlanRuns(runs []planRuns) []planRuns {
	runs = slices.Clone(runs)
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

// planEnds has the known ends of the runs of a query, in the order of time.
type planEnds []planEnd

type planEnd struct {
	at    time.Time
	shape string
}

func newPlanEnds(runs []planRuns) planEnds {
	ends := make(planEnds, 0, 2*len(runs))
	for _, r := range runs {
		ends = append(
			ends,
			planEnd{at: r.firstEnd, shape: r.shape},
			planEnd{at: r.lastEnd, shape: r.shape},
		)
	}
	slices.SortFunc(ends, func(a, b planEnd) int { return a.at.Compare(b.at) })
	return ends
}

// nextOther returns the first end at from or later of a run with another plan, or zero when there is none.
func (e planEnds) nextOther(shape string, from time.Time) time.Time {
	i, _ := slices.BinarySearchFunc(e, from, func(end planEnd, at time.Time) int { return end.at.Compare(at) })
	for _, end := range e[i:] {
		if end.shape != shape {
			return end.at
		}
	}
	return time.Time{}
}
