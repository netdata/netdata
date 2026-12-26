// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"fmt"
	"strings"
	"time"
)

// eventKind is the kind of event that a Function shows.
type eventKind struct {
	name        string
	filterHides bool // a filter of the event session can leave out some that the Function would show
}

var (
	deadlockEvents = eventKind{
		name:        "deadlock",
		filterHides: true,
	}
	// The page has a filter for this event, and it leaves out only what the Function does not show.
	errorEvents = eventKind{
		name: "error",
	}
)

// eventCoverage tells what one event session can prove. A session with no detected loss covers one continuous
// interval from the later of its start and its oldest retained file through now.
type eventCoverage struct {
	oldest      time.Time
	coveredFrom time.Time
	doubt       string
	noOlder     string
}

func newEventCoverage(
	name string,
	session *eventSession,
	oldest time.Time,
	events eventKind,
) *eventCoverage {
	c := &eventCoverage{
		oldest: oldest,
	}
	switch {
	case session.started.IsZero():
		c.doubt = fmt.Sprintf("The event session %q is stopped. Its earlier coverage is unknown.", name)
	case !session.hasEvent:
		c.doubt = fmt.Sprintf("The event session %q does not record %ss.", name, events.name)
	case session.filtered && events.filterHides:
		c.doubt = fmt.Sprintf("The event session %q has a filter for %ss.", name, events.name)
	case session.dropped > 0:
		c.doubt = fmt.Sprintf("SQL Server dropped events or buffers from %q. %s%ss may be missing.",
			name, strings.ToUpper(events.name[:1]), events.name[1:])
	case oldest.IsZero():
		c.doubt = fmt.Sprintf("The start of the retained history of %q is unknown.", name)
	default:
		c.coveredFrom = later(session.started, oldest)
	}
	return c
}

type coverageGap struct {
	from, to  time.Time
	uncertain bool
	text      string
}

// coverageGaps returns what the sources cannot prove about a timeframe. Coverage from one of them suffices. Before that
// there are at most two intervals: no retained data, then data from runs we cannot verify. A zero after or before means
// no limit, and a source can be nil.
func coverageGaps(after, before time.Time, events eventKind, sources ...*eventCoverage) []coverageGap {
	var oldest time.Time
	to := cmp.Or(before, time.Now())
	var doubt, noOlder string
	for _, s := range sources {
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
	if after.IsZero() && !before.IsZero() && !before.After(oldest) {
		// No lower bound was requested and nothing survives up to the
		// exclusive upper bound. The duration of this gap is unknown.
		return []coverageGap{{to: before, text: noOlder}}
	}
	from := cmp.Or(after, oldest)
	var gaps []coverageGap
	if !from.IsZero() && from.Before(oldest) && from.Before(to) {
		gaps = append(gaps, coverageGap{
			from: from,
			to:   earlier(to, oldest),
			text: noOlder,
		})
		from = oldest
	}
	if from.Before(to) {
		gaps = append(gaps, coverageGap{
			from:      from,
			to:        to,
			uncertain: true,
			text: cmp.Or(doubt, fmt.Sprintf(
				"Netdata cannot verify %s recording before the current event sessions started.", events.name)),
		})
	}
	return gaps
}

// listNotice is a row that tells something about the list.
type listNotice struct {
	name string
	at   time.Time
	text string
	info bool // nothing is wrong
}

// noticeIncomplete is the name of a notice when something can be missing, and nobody knows whether it is.
const noticeIncomplete = "May be incomplete"

func (n *listNotice) severity() string {
	if n.info {
		return severityNormal
	}
	return severityWarning
}

func (n *listNotice) String() string {
	if n.name == "" {
		return n.text
	}
	return n.name + ". " + n.text
}

func gapNotices(gaps []coverageGap) []listNotice {
	notices := make([]listNotice, 0, len(gaps))
	for _, gap := range gaps {
		notice := listNotice{
			name: "Not recorded",
			at:   gap.from,
			text: gap.text,
		}
		if gap.uncertain {
			notice.name = noticeIncomplete
		}
		if !gap.from.IsZero() {
			notice.text = fmt.Sprintf("For %s from this time: %s", formatGapDuration(gap.to.Sub(gap.from)), gap.text)
		}
		notices = append(notices, notice)
	}
	return notices
}

// formatGapDuration rounds a duration to its two largest units.
func formatGapDuration(d time.Duration) string {
	const day = 24 * time.Hour
	switch {
	case d >= day:
		d = d.Round(time.Hour)
		return fmt.Sprintf("%dd %dh", d/day, d%day/time.Hour)
	case d >= time.Hour:
		d = d.Round(time.Minute)
		return fmt.Sprintf("%dh %dm", d/time.Hour, d%time.Hour/time.Minute)
	default:
		if d < time.Second {
			return "less than 1s"
		}
		return d.Round(time.Second).String()
	}
}
