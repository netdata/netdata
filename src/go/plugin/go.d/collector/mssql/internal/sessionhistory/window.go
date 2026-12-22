// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"cmp"
	"context"
	"slices"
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
	// Blocking has the interval of every complete sample that found blocked sessions, by sample ID.
	Blocking map[string]time.Duration
	// Unsampled are the parts of the time frame without samples of the Agent, in order of time.
	Unsampled []Unsampled
}

// Unsampled is a time in which the Agent took no samples, with what is known about it nevertheless.
type Unsampled struct {
	From, To time.Time
	Text     string
}

type span struct{ from, to time.Time }

// Window reads the samples and gaps of a time frame. An empty history, a window before its oldest row and one after
// its last row are times without samples too.
func (s *Stream) Window(ctx context.Context, from, to time.Time) (*Window, error) {
	w := &Window{
		Blocking: make(map[string]time.Duration),
	}
	var covered []span
	sampledAfter := false
	for sample, err := range s.Samples(ctx, from) {
		if err != nil {
			return nil, err
		}
		if sample.Time.After(to) {
			sampledAfter = true
			// It can stand for the end of the window.
		} else if sample.BlockedSessions > 0 {
			w.Blocking[sample.ID] = sample.Interval
		}
		covered = append(covered, span{sample.Time.Add(-sample.Interval), sample.Time})
	}

	gaps, err := s.gaps(ctx, from)
	if err != nil {
		return nil, err
	}
	least := min(minHole, to.Sub(from)) // a short window can lie inside a gap
	for _, gap := range gaps {
		covered = append(covered, span{gap.From, gap.To})
		part := Unsampled{
			From: later(gap.From, from),
			To:   earlier(gap.To, to),
			Text: gap.Summary(),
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
	slices.SortFunc(w.Unsampled, func(a, b Unsampled) int { return a.From.Compare(b.From) })
	return w, nil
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
