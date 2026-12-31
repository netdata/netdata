// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
)

const (
	// Rounding leaves tiny holes between samples. One failed sample leaves up to a second, or 5 seconds in rows of
	// earlier versions.
	minHole = 10 * time.Second
	// One sample can have failed, up to 12 seconds after the last good one, and the next can still be on its way. It
	// comes up to 12 seconds later and takes up to 5 seconds.
	minHoleAtEnd = 29 * time.Second
)

// Window is what the history of a job says about a time frame.
type Window struct {
	// Committed contains the IDs of all sample markers in the selection, including idle samples.
	Committed map[string]bool
	// Samples are in order of time, without those that stand for no time in the selection. Their parts of the selection do
	// not overlap.
	Samples []SampledPart
	// Unsampled lists sampling gaps and lost blockers in time order.
	Unsampled []Unsampled

	expected map[string]expectedHeads
}

type expectedHeads struct {
	order    int // of the sample among all samples of the time frame
	at       time.Time
	duration time.Duration // time credited to the sample, counting overlaps once
	count    int
	cut      bool
}

// Unsampled describes an interval with missing samples or blockers.
type Unsampled struct {
	From, To time.Time
	Text     string
	// MissingHeads is set for the time of samples that lack blockers. It can lie in a gap, when reports lost them.
	MissingHeads bool
	// Reported is set by SampledTime when SQL Server reported lock waits for this time.
	Reported bool
	gap      *Gap
}

type span struct{ from, to time.Time }

// Window reads the samples and gaps of a time frame. An empty history, a window before its oldest row and one after
// its last row are times without samples too.
func (s *Stream) Window(ctx context.Context, from, to time.Time) (*Window, error) {
	// First, because a gap that is closed later has samples that the reads below can miss.
	gaps, err := s.gaps(ctx, from, to)
	if err != nil {
		return nil, err
	}
	w := &Window{
		Committed: make(map[string]bool),
		expected:  make(map[string]expectedHeads),
	}
	samples, endCoverageStart, sampledAfter, err := w.readSamples(ctx, s, gaps, from, to)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(samples, func(a, b Sample) int {
		// A report exactly at recovery can describe a wait that has already ended.
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(b.Source, a.Source))
	})

	covered := make([]span, 0, len(samples)+len(gaps)+1)
	last := from
	for i, sample := range samples {
		interval := span{sample.Time.Add(-sample.Interval), sample.Time}
		covered = append(covered, interval)
		counted := sample.Time.Sub(later(interval.from, last))
		last = sample.Time
		if counted > 0 {
			w.Samples = append(w.Samples, SampledPart{
				From:     sample.Time.Add(-counted),
				To:       sample.Time,
				Sessions: sample.Sessions,
				id:       sample.ID,
			})
		}
		// Logs includes the left endpoint and tied timestamps. A marker
		// with no time to credit still needs its heads verified.
		if sample.BlockedSessions > 0 {
			w.expected[sample.ID] = expectedHeads{
				order:    i,
				at:       sample.Time,
				duration: counted,
				count:    sample.Heads,
				cut:      sample.Heads > sample.StoredSessions && sample.Sessions > sample.StoredSessions,
			}
		}
	}
	if endCoverageStart.Before(to) {
		covered = append(covered, span{endCoverageStart, to})
	}

	least := min(minHole, to.Sub(from)) // a short window can lie inside a gap
	for _, gap := range gaps {
		covered = append(covered, span{gap.From, gap.To})
		part := Unsampled{
			From: later(gap.From, from),
			To:   earlier(gap.To, to),
			Text: gap.Summary(),
			gap:  &gap,
		}
		if part.To.Sub(part.From) >= least {
			w.Unsampled = append(w.Unsampled, part)
		}
	}

	holes := holesOf(covered, from, to, sampledAfter)
	if len(holes) > 0 {
		reasons, err := s.reasons(ctx, from)
		if err != nil {
			return nil, err
		}
		for _, hole := range holes {
			w.Unsampled = append(w.Unsampled, Unsampled{
				From: hole.from,
				To:   hole.to,
				Text: reasons(hole),
			})
		}
	}
	slices.SortFunc(w.Unsampled, compareUnsampled)
	return w, nil
}

// At the same start list longer outages before point warnings.
func compareUnsampled(a, b Unsampled) int {
	return cmp.Or(a.From.Compare(b.From), b.To.Compare(a.To), strings.Compare(a.Text, b.Text))
}

// readSamples uses one scan for the window and for checking the totals on closing gap rows. Retention can
// delete report samples before the closing row, including samples outside the selected part of a gap.
func (w *Window) readSamples(
	ctx context.Context, stream *Stream, gaps []Gap, from, to time.Time,
) (samples []Sample, endCoverageStart time.Time, sampledAfter bool, err error) {
	start := from
	expected := make(map[string]*Gap)
	for i := range gaps {
		gap := &gaps[i]
		if gap.Samples > 0 && gap.From.Before(to) {
			start = earlier(start, gap.From)
			expected[gap.SampleIDPrefix()] = gap
		}
	}

	endCoverageStart = to
	reports := make(map[string]bool)
	found := make(map[*Gap]int)
	for sample, err := range stream.Samples(ctx, start) {
		if err != nil {
			return nil, time.Time{}, false, err
		}
		if sample.Source == SourceReport {
			if gap := expected[reportPrefix(sample.ID)]; gap != nil {
				if reports[sample.ID] {
					continue
				}
				reports[sample.ID] = true
				found[gap]++
			}
		}
		if sample.Time.Before(from) || w.Committed[sample.ID] {
			continue
		}
		if sample.Time.After(to) {
			// Later intervals that overlap the window all cover its end. Only their earliest start matters.
			sampledAfter = true
			endCoverageStart = earlier(endCoverageStart, sample.Time.Add(-sample.Interval))
			continue
		}
		w.Committed[sample.ID] = true
		samples = append(samples, sample)
	}
	for _, gap := range expected {
		if found[gap] < gap.Samples {
			gap.Result, gap.Reason = GapIncomplete, reportsDeleted
		}
	}
	return samples, endCoverageStart, sampledAfter, nil
}

const reportsDeleted = "some are no longer stored"

func reportPrefix(id string) string {
	return id[:strings.LastIndexByte(id, '-')+1]
}

// CheckHeads visits the selected blockers and checks the number of roots against the same sample markers
// used for coverage. A file can disappear between scans, leaving only part of a sample behind.
//
// The duration is the time of the window that a sample stands for. Samples that stand for none, such as one at the start of
// the window, are checked but not visited.
func (w *Window) CheckHeads(
	ctx context.Context,
	stream *Stream,
	from time.Time,
	visit func(*StoredSession, time.Duration),
) error {
	if len(w.expected) == 0 {
		return nil
	}
	// A report has a single row per session, even on a retry. Live samples can
	// have several rows for different requests of the same session.
	type reportHead struct {
		sample  string
		session int
	}
	reported := make(map[reportHead]bool)
	found := make(map[string]int, len(w.expected))
	for row, err := range stream.Heads(ctx, from) {
		if err != nil {
			return err
		}
		id := row.Sample.ID
		want, ok := w.expected[id]
		if !ok {
			continue
		}
		if row.Source == SourceReport {
			key := reportHead{id, row.Session.ID}
			if reported[key] {
				continue
			}
			reported[key] = true
		}
		found[id]++
		if visit != nil && want.duration > 0 {
			visit(&row, want.duration)
		}
	}
	w.addLost(found)
	return nil
}

func (w *Window) addLost(found map[string]int) {
	gaps := make(map[string]*Unsampled)
	for i := range w.Unsampled {
		if gap := w.Unsampled[i].gap; gap != nil {
			gaps[gap.SampleIDPrefix()] = &w.Unsampled[i]
		}
	}
	type lostHeads struct {
		Unsampled
		order int
	}
	var lost []lostHeads
	for id, want := range w.expected {
		if found[id] >= want.count {
			continue
		}
		text := "Some rows that name blockers are no longer stored"
		if want.cut {
			text = "The sample row limit left out some blockers"
		}
		// The gap was complete when it was written. Now it cannot say that nothing is lost.
		if part := gaps[reportPrefix(id)]; part != nil && part.gap.Result == GapComplete {
			part.gap.Result, part.gap.Reason = GapIncomplete, reportsDeleted
			part.Text = part.gap.Summary()
		}
		lost = append(lost, lostHeads{
			Unsampled: Unsampled{
				From:         want.at.Add(-want.duration),
				To:           want.at,
				Text:         text,
				MissingHeads: true,
			},
			order: want.order,
		})
	}
	slices.SortFunc(lost, func(a, b lostHeads) int { return cmp.Compare(a.order, b.order) })
	for i, part := range lost {
		// Samples that follow each other become one part. A complete sample between them can be as short as a hole.
		if i > 0 && part.order == lost[i-1].order+1 && part.Text == lost[i-1].Text &&
			part.From.Sub(lost[i-1].To) < minHole {
			w.Unsampled[len(w.Unsampled)-1].To = part.To
			continue
		}
		w.Unsampled = append(w.Unsampled, part.Unsampled)
	}
	slices.SortFunc(w.Unsampled, compareUnsampled)
}

// holesOf returns the parts of a time frame that no span covers.
func holesOf(covered []span, from, to time.Time, sampledAfter bool) []span {
	slices.SortFunc(covered, func(a, b span) int {
		return cmp.Or(a.from.Compare(b.from), a.to.Compare(b.to))
	})
	var holes []span
	least := min(minHole, to.Sub(from))
	at := from
	for _, c := range covered {
		if !c.from.Before(to) {
			break
		}
		if c.from.Sub(at) >= least {
			holes = append(holes, span{at, c.from})
		}
		at = later(at, c.to)
	}
	if !sampledAfter {
		least = min(minHoleAtEnd, to.Sub(from))
	}
	if to.After(at) && to.Sub(at) >= least {
		holes = append(holes, span{at, to})
	}
	return holes
}

const nothingStored = "Nothing is stored for this time"

// reasons returns a function that says why a hole has no samples and no gap. That is mostly the time since the last
// sample, because a gap is noted only when sampling works again.
func (s *Stream) reasons(ctx context.Context, from time.Time) (func(span) string, error) {
	last, err := s.LastSample(ctx)
	if err != nil {
		return nil, err
	}
	// The failure that ended the sampling can be older than the window. Without any sample, all failures count.
	var sampledTo time.Time
	if last != nil {
		sampledTo = last.Time
	}
	var failures []Failure
	for failure, err := range s.Failures(ctx, earlier(from, sampledTo)) {
		if err != nil {
			return nil, err
		}
		failures = append(failures, failure)
	}
	return func(hole span) string {
		if sampledTo.Before(hole.from) {
			hole.from = sampledTo
		}
		for _, failure := range slices.Backward(failures) {
			if !failure.Time.Before(hole.from) && !failure.Time.After(hole.to) {
				return failure.message()
			}
		}
		return nothingStored
	}, nil
}

func earlier(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
