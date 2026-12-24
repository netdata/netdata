// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"fmt"
	"time"
)

// An unfiltered session with no detected loss covers one continuous interval
// from the later of its start and its oldest retained file through now.
type deadlockSource struct {
	oldest      time.Time
	coveredFrom time.Time
	doubt       string
	noOlder     string
}

func newDeadlockSource(name string, session *eventSession, oldest time.Time) *deadlockSource {
	s := &deadlockSource{oldest: oldest}
	switch {
	case session.started.IsZero():
		s.doubt = fmt.Sprintf("The event session %q is stopped. Its earlier coverage is unknown.", name)
	case !session.hasEvent:
		s.doubt = fmt.Sprintf("The event session %q does not record deadlocks.", name)
	case session.filtered:
		s.doubt = fmt.Sprintf("The event session %q has a filter for deadlocks.", name)
	case session.dropped > 0:
		s.doubt = fmt.Sprintf("SQL Server dropped events or buffers from %q. Deadlocks may be missing.", name)
	case oldest.IsZero():
		s.doubt = fmt.Sprintf("The start of the retained history of %q is unknown.", name)
	default:
		s.coveredFrom = later(session.started, oldest)
	}
	return s
}

type recordingGap struct {
	from, to  time.Time
	uncertain bool
	text      string
}

// Coverage from either session suffices. Before that there are at most two
// intervals: no retained data, then data from runs we cannot verify.
func (r *deadlockReader) gaps(health, extra *deadlockSource) []recordingGap {
	var oldest time.Time
	to := cmp.Or(r.before, time.Now())
	var doubt, noOlder string
	for _, s := range []*deadlockSource{health, extra} {
		if s == nil {
			continue
		}
		if !s.oldest.IsZero() && (oldest.IsZero() || s.oldest.Before(oldest)) {
			oldest = s.oldest
		}
		if !s.coveredFrom.IsZero() {
			to = earlier(to, s.coveredFrom)
		}
		noOlder = cmp.Or(noOlder, s.noOlder)
		doubt = cmp.Or(doubt, s.doubt)
	}

	noOlder = cmp.Or(noOlder, "No older records were available to Netdata.")
	if r.after.IsZero() && !r.before.IsZero() && !r.before.After(oldest) {
		// No lower bound was requested and nothing survives up to the
		// exclusive upper bound. The duration of this gap is unknown.
		return []recordingGap{{to: r.before, text: noOlder}}
	}
	from := cmp.Or(r.after, oldest)
	var gaps []recordingGap
	if !from.IsZero() && from.Before(oldest) && from.Before(to) {
		gaps = append(gaps, recordingGap{
			from: from, to: earlier(to, oldest),
			text: noOlder,
		})
		from = oldest
	}
	if from.Before(to) {
		gaps = append(gaps, recordingGap{
			from: from, to: to, uncertain: true,
			text: cmp.Or(doubt, "Netdata cannot verify deadlock recording before the current event sessions started."),
		})
	}
	return gaps
}
