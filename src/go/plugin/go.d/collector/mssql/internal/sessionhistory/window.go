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
	// Two parts with missing blockers become one across such a hole, but not across a complete sample, which stands for
	// 8 seconds or more.
	maxJoinedHole = 6 * time.Second
	// One sample can have failed, up to 12 seconds after the last good one, and the next can still be on its way. It
	// comes up to 12 seconds later and takes up to 5 seconds.
	minHoleAtEnd = 29 * time.Second
)

// Window is what the history of a job says about a time frame.
type Window struct {
	// Committed contains the IDs of all sample markers in the selection, including idle samples.
	Committed map[string]bool
	// Unsampled lists sampling gaps and lost blockers in time order.
	Unsampled []Unsampled

	expected map[string]expectedHeads
	// before contains the IDs of the sample markers in the last seconds before the selection.
	before map[string]bool
}

type expectedHeads struct {
	at       time.Time
	duration time.Duration // time credited to the sample, counting overlaps once
	count    int
	cut      bool
}

// Unsampled describes an interval with missing samples or blockers.
type Unsampled struct {
	From, To     time.Time
	Text         string
	MissingHeads bool
	// Reported is set by SampledTime when SQL Server reported lock waits for this time.
	Reported  bool
	gapPrefix string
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
		before:    make(map[string]bool),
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
	for _, sample := range samples {
		interval := span{sample.Time.Add(-sample.Interval), sample.Time}
		covered = append(covered, interval)
		counted := sample.Time.Sub(later(interval.from, last))
		last = sample.Time
		// Logs includes the left endpoint and tied timestamps. A marker
		// with no time to credit still needs its heads verified.
		if sample.BlockedSessions > 0 {
			w.expected[sample.ID] = expectedHeads{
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
			From:      later(gap.From, from),
			To:        earlier(gap.To, to),
			Text:      gap.Summary(),
			gapPrefix: gap.SampleIDPrefix(),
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

// Agent samples stand for less time than this: a longer time without samples is a gap.
const maxInterval = 25 * time.Second

// readSamples uses one scan for the window and for checking the totals on closing gap rows. Retention can
// delete report samples before the closing row, including samples outside the selected part of a gap.
func (w *Window) readSamples(
	ctx context.Context, stream *Stream, gaps []Gap, from, to time.Time,
) (samples []Sample, endCoverageStart time.Time, sampledAfter bool, err error) {
	beforeFrom := from.Add(-maxInterval)
	start := beforeFrom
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
		if sample.Time.Before(from) {
			if !sample.Time.Before(beforeFrom) {
				w.before[sample.ID] = true
			}
			continue
		}
		if w.Committed[sample.ID] {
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
			gap.Result, gap.Reason = GapIncomplete, "some are no longer stored"
		}
	}
	return samples, endCoverageStart, sampledAfter, nil
}

func reportPrefix(id string) string {
	return id[:strings.LastIndexByte(id, '-')+1]
}

// CheckHeads visits the selected blockers and checks the number of roots against the same sample markers
// used for coverage. A file can disappear between scans, leaving only part of a sample behind.
//
// The duration is the time of the window that a sample stands for. It is zero for a sample at the start of the window and
// for the samples in the seconds before, which tell what the blockers did when the first interval began.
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
	for row, err := range stream.Heads(ctx, from.Add(-maxInterval)) {
		if err != nil {
			return err
		}
		id := row.Sample.ID
		if w.before[id] {
			if visit != nil {
				visit(&row, 0)
			}
			continue
		}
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
		if visit != nil {
			visit(&row, want.duration)
		}
	}
	w.addLost(found)
	return nil
}

func (w *Window) addLost(found map[string]int) {
	gaps := make(map[string]*Unsampled)
	for i := range w.Unsampled {
		if prefix := w.Unsampled[i].gapPrefix; prefix != "" {
			gaps[prefix] = &w.Unsampled[i]
		}
	}
	var lost []Unsampled
	for id, want := range w.expected {
		if found[id] >= want.count {
			continue
		}
		text := "Some rows that name blockers are no longer stored"
		if want.cut {
			text = "The sample row limit left out some blockers"
		}
		// Replace a gap's coverage claim instead of showing contradictory notes for the same time.
		if gap := gaps[reportPrefix(id)]; gap != nil {
			if !gap.MissingHeads || want.cut {
				gap.Text = text
				gap.MissingHeads = true
			}
			continue
		}
		lost = append(lost, Unsampled{
			From:         want.at.Add(-want.duration),
			To:           want.at,
			Text:         text,
			MissingHeads: true,
		})
	}
	slices.SortFunc(lost, compareUnsampled)
	var previous *Unsampled
	for _, part := range lost {
		if previous != nil && part.Text == previous.Text && part.From.Sub(previous.To) < maxJoinedHole {
			previous.To = later(previous.To, part.To)
			continue
		}
		w.Unsampled = append(w.Unsampled, part)
		previous = &w.Unsampled[len(w.Unsampled)-1]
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
