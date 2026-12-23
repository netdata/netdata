// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	// Rounding leaves tiny holes between samples, and one failed sample leaves a hole of some seconds.
	minHole = 10 * time.Second
	// The next sample can still be on its way.
	minHoleAtEnd = 25 * time.Second
)

// Window is what the history of a job says about a time frame.
type Window struct {
	// Blocking has every complete sample that found blocked sessions, by sample ID, with the time that it stands for.
	// No time counts twice, also when a clock was set back.
	Blocking map[string]time.Duration
	// Unsampled are the parts of the time frame without samples of the Agent, in order of time.
	Unsampled []Unsampled

	blockingAt map[string]time.Time // the times of the samples in Blocking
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
	// First, because a gap that is closed later has samples that the reads below can miss.
	gaps, err := s.gaps(ctx, from)
	if err != nil {
		return nil, err
	}
	if err := s.checkFilled(ctx, gaps); err != nil {
		return nil, err
	}
	var samples []Sample
	for sample, err := range s.Samples(ctx, from) {
		if err != nil {
			return nil, err
		}
		samples = append(samples, sample)
	}
	slices.SortStableFunc(samples, func(a, b Sample) int { return a.Time.Compare(b.Time) })

	w := &Window{
		Blocking:   make(map[string]time.Duration),
		blockingAt: make(map[string]time.Time),
	}
	covered := make([]span, 0, len(samples)+len(gaps))
	var last time.Time
	for _, sample := range samples {
		interval := span{sample.Time.Add(-sample.Interval), sample.Time}
		covered = append(covered, interval)
		counted := sample.Time.Sub(later(interval.from, last))
		last = sample.Time
		if sample.BlockedSessions > 0 && counted > 0 && !sample.Time.After(to) {
			w.Blocking[sample.ID] = counted
			w.blockingAt[sample.ID] = sample.Time
		}
	}
	// A later sample can stand for the end of the window.
	sampledAfter := last.After(to)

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
	w.sortUnsampled()
	return w, nil
}

func (w *Window) sortUnsampled() {
	slices.SortFunc(w.Unsampled, func(a, b Unsampled) int { return a.From.Compare(b.From) })
}

// AddLost takes the IDs of the samples in Blocking whose blockers the caller has found, and adds the times of the others
// to Unsampled. A sample is stored with at least one blocker, but its rows can be in two files. One of them can be gone:
// deleted by the limits of the history, or damaged and set aside, also between two reads.
func (w *Window) AddLost(found map[string]bool) {
	var lost []span
	for id, at := range w.blockingAt {
		if !found[id] {
			lost = append(lost, span{at.Add(-w.Blocking[id]), at})
		}
	}
	slices.SortFunc(lost, func(a, b span) int { return a.from.Compare(b.from) })
	for i, part := range lost {
		if i > 0 && part.from.Sub(lost[i-1].to) < minHole {
			w.Unsampled[len(w.Unsampled)-1].To = part.to
			continue
		}
		w.Unsampled = append(w.Unsampled, Unsampled{
			From: part.from,
			To:   part.to,
			Text: "Sessions were blocked, but the rows that name the blockers are no longer stored",
		})
	}
	w.sortUnsampled()
}

// checkFilled corrects gaps that were filled when some of their samples are no longer there. The row that closes a gap
// is newer than these samples, so the limits of the history delete it last. It can also be in a later file than they
// are, and the journal sets a damaged file aside.
func (s *Stream) checkFilled(ctx context.Context, gaps []Gap) error {
	filled := make(map[string]*Gap)
	var from time.Time
	for i := range gaps {
		if gap := &gaps[i]; gap.Samples > 0 {
			filled[gap.SampleIDPrefix()] = gap
			if from.IsZero() || gap.From.Before(from) {
				from = gap.From
			}
		}
	}
	if len(filled) == 0 {
		return nil
	}
	found := make(map[*Gap]map[string]bool, len(filled))
	for sample, err := range s.samples(
		ctx,
		from,
		eventjournal.FieldMatch{
			Name:  FieldEvent,
			Value: EventSample,
		},
		eventjournal.FieldMatch{
			Name:  FieldSource,
			Value: SourceReport,
		},
	) {
		if err != nil {
			return err
		}
		gap := filled[sample.ID[:strings.LastIndexByte(sample.ID, '-')+1]]
		if gap == nil {
			continue
		}
		if found[gap] == nil {
			found[gap] = make(map[string]bool)
		}
		found[gap][sample.ID] = true
	}
	for _, gap := range filled {
		if len(found[gap]) < gap.Samples {
			gap.Result, gap.Reason = GapIncomplete, "some of them are no longer stored"
		}
	}
	return nil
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
