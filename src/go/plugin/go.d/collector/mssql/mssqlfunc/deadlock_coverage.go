// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sync"
	"time"
)

const (
	// recordingGapLimit is the highest number of single rows for times without a complete record.
	recordingGapLimit = 10

	// healthRunsRetry keeps a dashboard that refreshes itself from repeating a read that takes too long.
	healthRunsRetry = 10 * time.Minute
)

// endOfTime is after all times. An event session that runs records up to it.
var endOfTime = time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)

type timeRange struct {
	from, to time.Time
}

// recordingGap is a time in which SQL Server recorded nothing, or can have missed deadlocks.
type recordingGap struct {
	timeRange // both zero for several times together
	uncertain bool
	text      string
}

// doubts reports whether the source recorded in this time, but not reliably.
func (s *deadlockSource) doubts(part timeRange) bool {
	return s != nil && s.doubt != "" && !s.started.IsZero() && part.to.After(later(s.started, s.oldest))
}

// hasRecords reports whether SQL Server still has records of the source from this time.
func (s *deadlockSource) hasRecords(part timeRange) bool {
	return s != nil && !s.oldest.IsZero() && part.to.After(s.oldest)
}

// uncovered returns the parts of a timeframe that no range covers. It ignores parts below one second.
func uncovered(window timeRange, covered []timeRange) []timeRange {
	covered = slices.SortedFunc(slices.Values(covered), func(a, b timeRange) int { return a.from.Compare(b.from) })
	var parts []timeRange
	add := func(to time.Time) {
		if to.Sub(window.from) >= time.Second {
			parts = append(parts, timeRange{from: window.from, to: to})
		}
	}
	for _, c := range covered {
		if !c.from.Before(window.to) {
			break
		}
		add(c.from)
		window.from = later(window.from, c.to)
	}
	add(window.to)
	return parts
}

// gaps returns the parts of the timeframe for which nobody can say that the list of deadlocks is complete. Both sources
// can be nil.
func (r *deadlockReader) gaps(ctx context.Context, health, extra *deadlockSource) []recordingGap {
	sources := slices.DeleteFunc([]*deadlockSource{health, extra}, func(s *deadlockSource) bool { return s == nil })
	var oldest time.Time // of all that SQL Server still has
	for _, source := range sources {
		if oldest.IsZero() || !source.oldest.IsZero() && source.oldest.Before(oldest) {
			oldest = source.oldest
		}
	}
	noOlderText := "SQL Server has no older records."
	if health != nil {
		noOlderText = cmp.Or(health.noOlder, noOlderText)
	}
	now := time.Now()
	window := timeRange{
		from: r.after,
		to:   cmp.Or(r.before, now),
	}
	if window.from.IsZero() {
		window.from = oldest
	}
	missing := func() []timeRange {
		var covered []timeRange
		for _, source := range sources {
			covered = append(covered, source.covered...)
		}
		return uncovered(window, covered)
	}

	parts := missing()
	runsUnknown := false
	if health != nil && health.target.filePath != "" && slices.ContainsFunc(parts, func(part timeRange) bool {
		return health.hasRecords(part) && (health.started.IsZero() || part.from.Before(health.started))
	}) {
		// Only the older runs of the event session need this proof. It is expensive.
		runs, err := r.healthRuns.read(ctx, r.db, health)
		if err != nil {
			r.log.Debugf("deadlock-info: cannot read when %s was running: %v", healthSessionName, err)
			runsUnknown = true
		}
		for _, run := range runs {
			// SQL Server can have deleted files since Netdata read them.
			if run.from = later(run.from, health.oldest); run.to.After(run.from) {
				health.covered = append(health.covered, run)
			}
		}
		parts = missing()
	}

	var gaps []recordingGap
	for _, part := range parts {
		if part.from.Before(oldest) {
			gaps = append(gaps, recordingGap{
				timeRange: timeRange{from: part.from, to: earlier(part.to, oldest)},
				text:      noOlderText,
			})
			part.from = oldest
		}
		if part.to.Sub(part.from) < time.Second {
			continue
		}
		gap := recordingGap{
			timeRange: part,
			uncertain: true,
		}
		const runsUnknownText = "Netdata cannot tell whether the event session %q ran all the time."
		switch {
		case health.doubts(part):
			gap.text = health.doubt
		case extra.doubts(part):
			gap.text = extra.doubt
		case health.hasRecords(part) && runsUnknown:
			gap.text = fmt.Sprintf(runsUnknownText, healthSessionName)
		case !health.hasRecords(part) && extra.hasRecords(part):
			gap.text = fmt.Sprintf(runsUnknownText, extra.name)
		default:
			gap.uncertain = false
			gap.text = "SQL Server or its event session was stopped for all or a part of this time."
		}
		gaps = append(gaps, gap)
	}
	return limitGaps(gaps)
}

// limitGaps keeps the longest times and joins the others into one entry.
func limitGaps(gaps []recordingGap) []recordingGap {
	if len(gaps) <= recordingGapLimit {
		return gaps
	}
	length := func(g recordingGap) time.Duration { return g.to.Sub(g.from) }
	slices.SortStableFunc(gaps, func(a, b recordingGap) int { return cmp.Compare(length(b), length(a)) })
	var total time.Duration
	for _, gap := range gaps[recordingGapLimit:] {
		total += length(gap)
	}
	rest := recordingGap{
		text: fmt.Sprintf(
			"There are %d shorter times like these, %s in total.",
			len(gaps)-recordingGapLimit,
			total.Round(time.Second),
		),
	}
	gaps = gaps[:recordingGapLimit]
	slices.SortFunc(gaps, func(a, b recordingGap) int { return a.from.Compare(b.from) })
	return append(gaps, rest)
}

// healthRunCache keeps when the event session system_health recorded before its last start. That no longer changes, and
// SQL Server needs seconds to read months of events.
type healthRunCache struct {
	mu   sync.Mutex
	last healthRuns
}

type healthRuns struct {
	started time.Time // of the current run
	covered []timeRange
	err     error
	retry   time.Time // when to read again after an error
}

// SQL Server records this event every minute.
const queryHealthHeartbeats = `
SELECT SUBSTRING(event_data, CHARINDEX(N'timestamp="', event_data) + 11, 24)
FROM sys.fn_xe_file_target_read_file(@filePath, NULL, NULL, NULL)
WHERE object_name = N'scheduler_monitor_system_health_ring_buffer_recorded';
`

func (c *healthRunCache) read(ctx context.Context, db Queryer, health *deadlockSource) ([]timeRange, error) {
	c.mu.Lock()
	last := c.last
	c.mu.Unlock()
	// SQL Server calculates the start again for every read, with a small error.
	if !health.started.IsZero() && health.started.Sub(last.started).Abs() < time.Second &&
		(last.err == nil || time.Now().Before(last.retry)) {
		return last.covered, last.err
	}

	covered, err := readHealthRuns(ctx, db, health)
	if ctx.Err() == nil {
		c.mu.Lock()
		c.last = healthRuns{
			started: health.started,
			covered: covered,
			err:     err,
			retry:   time.Now().Add(healthRunsRetry),
		}
		c.mu.Unlock()
	}
	return covered, err
}

func readHealthRuns(ctx context.Context, db Queryer, health *deadlockSource) ([]timeRange, error) {
	if deadline, ok := ctx.Deadline(); ok {
		// The list of deadlocks is useful without this proof.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
		defer cancel()
	}
	beats := []time.Time{health.oldest}
	err := sessionReader{
		db: db,
	}.query(ctx, func(rows *sql.Rows) error {
		var text string
		if err := rows.Scan(&text); err != nil {
			return err
		}
		at, err := time.Parse(eventTimeLayout, text)
		if err == nil && (health.started.IsZero() || at.Before(health.started)) {
			beats = append(beats, at)
		}
		return nil
	}, queryHealthHeartbeats, sql.Named("filePath", health.target.filePath))
	if err != nil {
		return nil, err
	}
	return joinHeartbeats(beats), nil
}

// joinHeartbeats returns the times in which a heartbeat follows another without a pause.
func joinHeartbeats(beats []time.Time) []timeRange {
	// The first heartbeat comes a minute after a start, so a restart makes a pause of more than a minute.
	const pause = 90 * time.Second
	slices.SortFunc(beats, time.Time.Compare)
	var runs []timeRange
	for _, at := range beats {
		if last := len(runs) - 1; last >= 0 && at.Sub(runs[last].to) <= pause {
			runs[last].to = at
		} else {
			runs = append(runs, timeRange{from: at, to: at})
		}
	}
	return runs
}
