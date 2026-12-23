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
	// Rounding leaves tiny holes between samples, and one failed sample leaves a hole of some seconds.
	minHole = 10 * time.Second
	// The next sample can still be on its way.
	minHoleAtEnd = 25 * time.Second
)

// Window is what the history of a job says about a time frame.
type Window struct {
	// Committed contains the IDs of all sample markers in the selection, including idle samples.
	Committed map[string]bool
	// Blocking has every complete sample that found blocked sessions, by sample ID, with the time that it stands for.
	// No time counts twice, also when a clock was set back.
	Blocking map[string]time.Duration
	// Unsampled lists sampling gaps and lost blockers in time order.
	Unsampled []Unsampled

	expected map[string]expectedHeads
}

type expectedHeads struct {
	at      time.Time
	count   int
	blocked int // fallback for older markers without a head count
	cut     bool
}

// Unsampled describes an interval with missing samples or blockers.
type Unsampled struct {
	From, To     time.Time
	Text         string
	MissingHeads bool
	gapPrefix    string
}

type span struct{ from, to time.Time }

// Window reads the samples and gaps of a time frame. An empty history, a window before its oldest row and one after
// its last row are times without samples too.
func (s *Stream) Window(ctx context.Context, from, to time.Time) (*Window, error) {
	// First, because a gap that is closed later has samples that the reads below can miss.
	gaps, err := s.gaps(ctx, from)
	if err != nil {
		return nil, err
	}
	w := &Window{
		Committed: make(map[string]bool),
		Blocking:  make(map[string]time.Duration),
		expected:  make(map[string]expectedHeads),
	}
	samples, err := w.readSamples(ctx, s, gaps, from, to)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(samples, func(a, b Sample) int {
		// A report exactly at recovery can describe a wait that has already ended.
		return cmp.Or(a.Time.Compare(b.Time), strings.Compare(b.Source, a.Source))
	})

	covered := make([]span, 0, len(samples)+len(gaps))
	last := from
	for _, sample := range samples {
		interval := span{sample.Time.Add(-sample.Interval), sample.Time}
		covered = append(covered, interval)
		counted := sample.Time.Sub(later(interval.from, last))
		last = sample.Time
		if sample.BlockedSessions > 0 && counted > 0 && !sample.Time.After(to) {
			w.Blocking[sample.ID] = counted
			w.expected[sample.ID] = expectedHeads{
				at:      sample.Time,
				count:   sample.Heads,
				blocked: sample.BlockedSessions,
				cut:     sample.Heads > sample.StoredSessions && sample.Sessions > sample.StoredSessions,
			}
		}
	}
	// A later sample can stand for the end of the window.
	sampledAfter := last.After(to)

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
	w.sortUnsampled()
	return w, nil
}

func (w *Window) sortUnsampled() {
	slices.SortFunc(w.Unsampled, func(a, b Unsampled) int { return a.From.Compare(b.From) })
}

// readSamples uses one scan for the window and for checking the totals on closing gap rows. Retention can
// delete report samples before the closing row, including samples outside the selected part of a gap.
func (w *Window) readSamples(ctx context.Context, stream *Stream, gaps []Gap, from, to time.Time) ([]Sample, error) {
	start := from
	expected := make(map[string]*Gap)
	for i := range gaps {
		gap := &gaps[i]
		if gap.Samples > 0 && gap.From.Before(to) {
			start = earlier(start, gap.From)
			expected[gap.SampleIDPrefix()] = gap
		}
	}

	var samples []Sample
	reports := make(map[string]bool)
	found := make(map[*Gap]int)
	for sample, err := range stream.Samples(ctx, start) {
		if err != nil {
			return nil, err
		}
		if sample.Source == SourceReport {
			if reports[sample.ID] {
				continue
			}
			reports[sample.ID] = true
			if gap := expected[reportPrefix(sample.ID)]; gap != nil {
				found[gap]++
			}
		}
		if sample.Time.Before(from) || w.Committed[sample.ID] {
			continue
		}
		if !sample.Time.After(to) {
			w.Committed[sample.ID] = true
		}
		samples = append(samples, sample)
	}
	for _, gap := range expected {
		if found[gap] < gap.Samples {
			gap.Result, gap.Reason = GapIncomplete, "some are no longer stored"
		}
	}
	return samples, nil
}

func reportPrefix(id string) string {
	return id[:strings.LastIndexByte(id, '-')+1]
}

// CheckHeads visits the selected blockers and checks the number of roots against the same sample markers
// used for coverage. A file can disappear between scans, leaving only part of a sample behind.
func (w *Window) CheckHeads(
	ctx context.Context,
	stream *Stream,
	from time.Time,
	visit func(*StoredSession, time.Duration),
) error {
	if len(w.Blocking) == 0 {
		return nil
	}
	// A report has a single row per session, even on a retry. Live samples can
	// have several rows for different requests of the same session.
	type reportHead struct {
		sample  string
		session int
	}
	reported := make(map[reportHead]bool)
	found := make(map[string]int, len(w.Blocking))
	for row, err := range stream.Heads(ctx, from) {
		if err != nil {
			return err
		}
		id := row.Sample.ID
		interval, ok := w.Blocking[id]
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
		// Old markers have no head count. The sum over all trees must at least
		// cover the number of distinct blocked sessions in the sample.
		if w.expected[id].count == 0 {
			found[id] += row.Session.BlockedSessions
		} else {
			found[id]++
		}
		if visit != nil {
			visit(&row, interval)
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
		if found[id] >= cmp.Or(want.count, want.blocked) {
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
			From:         want.at.Add(-w.Blocking[id]),
			To:           want.at,
			Text:         text,
			MissingHeads: true,
		})
	}
	slices.SortFunc(lost, func(a, b Unsampled) int { return a.From.Compare(b.From) })
	for i, part := range lost {
		if i > 0 && part.Text == lost[i-1].Text && part.From.Sub(lost[i-1].To) < minHole {
			w.Unsampled[len(w.Unsampled)-1].To = part.To
			continue
		}
		w.Unsampled = append(w.Unsampled, part)
	}
	w.sortUnsampled()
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
		return "Nothing is stored for this time"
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
