// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

const (
	// queryWaitsGroupLimit bounds the memory for a server that runs many different queries, such as statements that an
	// application builds with a changing number of parameters. It is 25 times the rows of the table, so that the queries
	// which are dropped too early are far from the ones that the table lists.
	queryWaitsGroupLimit = 5000
	// queryWaitsDetailLimit is the same for the applications, blockers and wait types of one row, which only names the
	// one with the most time.
	queryWaitsDetailLimit = 100

	queryWaitsBars = 60
)

// waitGroup is what a row of Query Waits and a part of its chart are about: a query, or the value of another view.
type waitGroup struct {
	query sessionhistory.QueryID
	value string
}

func (g waitGroup) compare(other waitGroup) int {
	return cmp.Or(g.query.Compare(other.query), strings.Compare(g.value, other.value))
}

// waitLine is the time that sessions spent in a group: 5 sessions for 1 minute are 5 minutes.
type waitLine struct {
	group      waitGroup
	total      time.Duration
	byActivity [waitcategory.ActivityIdle]time.Duration
	byBar      []time.Duration

	samples    int // with at least one session
	lastSample int

	waitTypes    tally[string]
	applications tally[string]                 // only in the view by query
	queries      tally[sessionhistory.QueryID] // only in the other views
	blockers     tally[sessionhistory.BlockingRoot]
}

func newWaitLine(group waitGroup, bars int) *waitLine {
	return &waitLine{
		group:      group,
		byBar:      make([]time.Duration, bars),
		lastSample: -1,
	}
}

// merge adds the time of a line. Samples can have both lines, so their number is not known.
func (l *waitLine) merge(other *waitLine) {
	l.total += other.total
	for i, d := range other.byActivity {
		l.byActivity[i] += d
	}
	for i, d := range other.byBar {
		l.byBar[i] += d
	}
}

func (l *waitLine) compareTime(other *waitLine) int {
	return cmp.Or(cmp.Compare(other.total, l.total), l.group.compare(other.group))
}

// waitBars divides a timeframe into bars of equal width. They start at multiples of the width, so that a bar keeps its
// time when the timeframe moves on. The first and the last one can be partly outside of the timeframe.
type waitBars struct {
	start time.Time
	width time.Duration
	count int
}

func newWaitBars(after, before time.Time) waitBars {
	bars := waitBars{
		width: max(time.Minute, (before.Sub(after) / queryWaitsBars).Round(time.Minute)),
	}
	bars.start = later(after.Truncate(bars.width), time.Unix(1, 0))
	bars.count = max(1, int((before.Sub(bars.start)+bars.width-1)/bars.width))
	return bars
}

// barTime is the part of a sample's time that falls into a bar.
type barTime struct {
	bar  int
	time time.Duration
}

func (b waitBars) split(from, to time.Time) []barTime {
	var parts []barTime
	for from.Before(to) {
		bar := int(from.Sub(b.start) / b.width)
		end := earlier(to, b.start.Add(time.Duration(bar+1)*b.width))
		parts = append(parts, barTime{
			bar:  bar,
			time: end.Sub(from),
		})
		from = end
	}
	return parts
}

// queryWaitsFilter selects requests. A nil value selects all.
type queryWaitsFilter struct {
	query       *sessionhistory.QueryID
	application *string
}

func (f queryWaitsFilter) active() bool { return f.query != nil || f.application != nil }

// waitTimes adds up the time of the requests of a timeframe. A request in a sample stands for the whole time of the
// sample, because nothing is known about the time in between.
type waitTimes struct {
	view   *queryWaitsView
	filter queryWaitsFilter
	bars   waitBars

	samples  []sessionhistory.SampledPart
	split    [][]barTime     // of the samples
	recorded []time.Duration // by bar

	lines map[waitGroup]*waitLine
	// dropped has the time of the lines that were over the limit. It is nil without any.
	dropped *waitLine

	// Choices for the filters. Each filter ignores itself, so that it offers other choices than the selected one.
	queries      tally[sessionhistory.QueryID]
	applications tally[string]
}

func newWaitTimes(
	view *queryWaitsView,
	filter queryWaitsFilter,
	bars waitBars,
	samples []sessionhistory.SampledPart,
) *waitTimes {
	w := &waitTimes{
		view:     view,
		filter:   filter,
		bars:     bars,
		samples:  samples,
		split:    make([][]barTime, len(samples)),
		recorded: make([]time.Duration, bars.count),
		lines:    make(map[waitGroup]*waitLine),
	}
	for i, sample := range samples {
		w.split[i] = bars.split(sample.From, sample.To)
		for _, part := range w.split[i] {
			w.recorded[part.bar] += part.time
		}
	}
	return w
}

func (w *waitTimes) add(r *sessionhistory.ActiveRequest) {
	duration := w.samples[r.Sample].To.Sub(w.samples[r.Sample].From)
	matchesQuery := w.filter.query == nil || *w.filter.query == r.Query
	matchesApplication := w.filter.application == nil || *w.filter.application == r.Application
	if matchesApplication {
		w.queries.add(r.Query, duration, r.Sample, queryWaitsGroupLimit, sessionhistory.QueryID.Compare)
	}
	if matchesQuery {
		w.applications.add(r.Application, duration, r.Sample, queryWaitsGroupLimit, strings.Compare)
	}
	if !matchesQuery || !matchesApplication {
		return
	}

	line := w.line(w.view.group(r))
	line.total += duration
	line.byActivity[r.Activity] += duration
	for _, part := range w.split[r.Sample] {
		line.byBar[part.bar] += part.time
	}
	if line.lastSample != r.Sample { // the requests of a sample come one after the other
		line.lastSample = r.Sample
		line.samples++
	}
	line.waitTypes.add(r.WaitType, duration, r.Sample, queryWaitsDetailLimit, strings.Compare)
	if w.view.id == queryWaitsByQuery {
		line.applications.add(r.Application, duration, r.Sample, queryWaitsDetailLimit, strings.Compare)
	} else {
		line.queries.add(r.Query, duration, r.Sample, queryWaitsDetailLimit, sessionhistory.QueryID.Compare)
	}
	if r.Root.Session != "" {
		line.blockers.add(r.Root, duration, r.Sample, queryWaitsDetailLimit, compareBlockingRoots)
	}
}

func compareBlockingRoots(a, b sessionhistory.BlockingRoot) int {
	return cmp.Or(strings.Compare(a.Session, b.Session), strings.Compare(a.Application, b.Application))
}

func (w *waitTimes) line(group waitGroup) *waitLine {
	line, ok := w.lines[group]
	if ok {
		return line
	}
	if len(w.lines) == queryWaitsGroupLimit {
		w.dropSmallest()
	}
	line = newWaitLine(group, w.bars.count)
	w.lines[group] = line
	return line
}

// dropSmallest makes room for new groups. Keeping the first ones instead would hide a query that starts late.
func (w *waitTimes) dropSmallest() {
	if w.dropped == nil {
		w.dropped = newWaitLine(waitGroup{}, w.bars.count)
	}
	for _, line := range w.ranked()[len(w.lines)/2:] {
		w.dropped.merge(line)
		delete(w.lines, line.group)
	}
}

// ranked returns the lines, those with the most time first.
func (w *waitTimes) ranked() []*waitLine {
	lines := make([]*waitLine, 0, len(w.lines))
	for _, line := range w.lines {
		lines = append(lines, line)
	}
	slices.SortFunc(lines, (*waitLine).compareTime)
	return lines
}

// notStored returns the time of the sessions that were counted in the samples, but whose rows are missing.
func (w *waitTimes) notStored() *waitLine {
	line := newWaitLine(waitGroup{}, w.bars.count)
	for i, sample := range w.samples {
		missing := time.Duration(max(0, sample.Sessions-sample.Found))
		if missing == 0 {
			continue
		}
		line.samples++
		for _, part := range w.split[i] {
			line.total += missing * part.time
			line.byBar[part.bar] += missing * part.time
		}
	}
	return line
}

// tally ranks keys by their time and keeps those with the most. The times are for the order only: they are too short
// after keys were dropped.
type tally[K comparable] struct {
	times map[K]talliedTime
}

type talliedTime struct {
	total  time.Duration
	sample int // the last one that has the key
}

func (t *tally[K]) add(key K, duration time.Duration, sample, limit int, compare func(a, b K) int) {
	entry, ok := t.times[key]
	if !ok && len(t.times) == limit {
		t.dropSmallest(limit/2, compare)
	}
	if t.times == nil {
		t.times = make(map[K]talliedTime)
	}
	entry.total += duration
	entry.sample = sample
	t.times[key] = entry
}

// dropSmallest keeps the given number of keys. It takes the time of the largest key that it drops from each of the
// others. Without that, keys with much time at the start would push out a new one again and again, even when it has most
// of the time from then on. This way, each call takes more than keep times the time that any single key loses. So with a
// limit of 100, no key loses more than 1/50 of the whole time: one with more than 2 % is never lost, and the first one
// has at most 2 % less than the real first one.
func (t *tally[K]) dropSmallest(keep int, compare func(a, b K) int) {
	keys := t.ranked(compare)
	lost := t.times[keys[keep]].total
	for _, key := range keys[keep:] {
		delete(t.times, key)
	}
	for _, key := range keys[:keep] {
		entry := t.times[key]
		entry.total -= lost
		t.times[key] = entry
	}
}

// ranked returns the keys, those with the most time first.
func (t *tally[K]) ranked(compare func(a, b K) int) []K {
	keys := make([]K, 0, len(t.times))
	for key := range t.times {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b K) int {
		return cmp.Or(cmp.Compare(t.times[b].total, t.times[a].total), compare(a, b))
	})
	return keys
}
