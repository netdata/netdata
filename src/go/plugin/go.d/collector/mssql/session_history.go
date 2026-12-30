// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"iter"
	"math/rand/v2"
	"slices"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	sampleEvery   = 10 * time.Second // on average, see sampleDistance
	sampleTimeout = 5 * time.Second  // for all reads of a sample

	// maxSampleShift is how much earlier or later than sampleEvery a sample can come after the previous one.
	maxSampleShift = 2 * time.Second

	// A sample stands for the time since the previous one. That bridges one missed sample.
	maxSampleInterval = 2 * (sampleEvery + maxSampleShift)
	// Samples further apart than this have a gap between them. One missed sample makes none, two nearly always do.
	maxSampleDistance = 25 * time.Second

	sessionHistoryWarnEvery = time.Hour
)

// sampleDistance returns the time from one sample to the next. At exact distances, a short job that starts every minute
// would meet a sample every time or never. The distances are independent of each other, so the moment within the minute
// wanders, and the samples meet such a job as often as its share of the time.
func sampleDistance() time.Duration {
	return sampleEvery - maxSampleShift + rand.N(2*maxSampleShift+1)
}

// gapFillRetries are the times to wait after every failed fill. When reports cannot be read after the last one, the gap
// stays unfilled. When the history cannot be written, the last one repeats.
var gapFillRetries = []time.Duration{time.Minute, 5 * time.Minute, 15 * time.Minute}

// SessionHistory stores the session history of all jobs of the process.
type SessionHistory = sessionhistory.Store

// NewSessionHistory returns the session history under the Agent log directory. It is a process service.
func NewSessionHistory() *SessionHistory {
	return sessionhistory.NewStore(
		eventjournal.NamespaceDir(sessionhistory.Namespace),
		eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig),
	)
}

// recordSessions samples the sessions of the server for the session history until ctx ends. It has its own connection:
// neither a long Function nor metric collection can hold up a sample, and samples do not hold up them.
func (c *Collector) recordSessions(ctx context.Context) {
	policy, err := c.Functions.SessionHistory.Retention.Policy()
	if err != nil {
		return // Init has rejected it
	}
	db, err := c.newConnectionPool()
	if err != nil {
		return // Init has created such pools
	}
	defer func() { _ = db.Close() }()

	stream := c.openSessionHistory(ctx, policy)
	if stream == nil {
		return
	}
	defer stream.Release(ctx)

	recorder := &sessionRecorder{
		Logger:   c.Logger,
		sampler:  mssqlfunc.NewSessionSampler(db),
		distance: sampleDistance,
		stream:   stream,
		maxAge:   policy.MaxDuration,
		fill: func(ctx context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
			// Its reads can take long, so they must not use the connection of the samples.
			db, err := c.newConnectionPool()
			if err != nil {
				return nil, err
			}
			defer func() { _ = db.Close() }()
			eventSession := c.Functions.SessionHistory.BlockedProcessSessionName()
			return mssqlfunc.NewGapFiller(db, eventSession).Fill(ctx, gaps)
		},
	}
	recorder.run(ctx)
}

// openSessionHistory opens the stream of the job. It returns nil when the job or the process ends first.
func (c *Collector) openSessionHistory(ctx context.Context, policy eventjournal.Policy) *sessionhistory.Recorder {
	for {
		stream, err := c.sessionHistory.Record(ctx, c.Name, policy)
		if err == nil {
			return stream
		}
		if ctx.Err() != nil || errors.Is(err, eventjournal.ErrClosed) {
			return nil
		}
		c.Limit("mssql:session_history_open", 1, sessionHistoryWarnEvery).Warningf("session history: %v", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(sampleEvery):
		}
	}
}

type sessionSampler interface {
	Read(context.Context) (sessionhistory.Sample, []sessionhistory.Session, error)
}

// sessionStream is the history of the job. Nothing added is certain to be stored before Flush.
type sessionStream interface {
	Open(context.Context) (reopened bool, err error)
	AddSample(context.Context, sessionhistory.Sample, []sessionhistory.Session) error
	AddFailure(context.Context, sessionhistory.Failure) error
	AddGap(context.Context, sessionhistory.Gap) error
	Flush(context.Context) error

	LastSample(context.Context) (*sessionhistory.Sample, error)
	OpenGaps(ctx context.Context, from time.Time) ([]sessionhistory.Gap, error)
	Failures(ctx context.Context, from time.Time) iter.Seq2[sessionhistory.Failure, error]
	Reported(ctx context.Context, from time.Time) iter.Seq2[sessionhistory.StoredSession, error]
	Heads(ctx context.Context, from time.Time) iter.Seq2[sessionhistory.StoredSession, error]
}

// sessionRecorder takes samples, notes the times without them and fills these with what SQL Server reported.
type sessionRecorder struct {
	*logger.Logger
	sampler  sessionSampler
	distance func() time.Duration // from one sample to the next
	stream   sessionStream
	maxAge   time.Duration
	// fill reads the reports for gaps. It runs in its own goroutine, so that samples go on.
	fill func(context.Context, []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error)

	resumed bool // what the stream holds is known
	last    *sessionhistory.Sample
	lastAt  time.Time               // of the last sample, with the monotonic clock; zero when an earlier run took it
	failure *sessionhistory.Failure // the last one since the last sample
	// unstored is the first failure that could not be written. It goes to the history before the next row.
	unstored *sessionhistory.Failure
	gaps     []sessionhistory.Gap // still to fill, in order of time

	filling chan gapFillResult // of the fill that runs now, otherwise nil
	// outdated tells that the stream can have lost rows since the fill began: its gaps, or samples that it counts.
	outdated bool
	// A gap can open while another is backing off. Only an attempted gap spends a retry.
	retries         map[int64]gapRetry // by gap start in microseconds
	storageFailures int
	nextFill        time.Time // all reads need a working journal
}

type gapRetry struct {
	failures int
	next     time.Time
}

type gapFillResult struct {
	gaps  []mssqlfunc.ReportGap // of the attempt
	fills []mssqlfunc.GapFill
	err   error
	// storageErr is a problem with the journal. The gaps stay open, also when SQL Server has answered.
	storageErr error
}

func (r *sessionRecorder) run(ctx context.Context) {
	next := time.NewTimer(r.distance())
	defer next.Stop()
	// The fill owns its connection and sends one buffered result. A blocked file read must not hold up job
	// cancellation. Only this goroutine writes results to the stream.
	r.protected(func() { r.record(ctx) })
	for {
		r.startFill(ctx)
		select {
		case <-ctx.Done():
			return
		case <-next.C:
			// Before the sample, so that the time that it takes does not add to the distance.
			next.Reset(r.distance())
			r.protected(func() { r.record(ctx) })
		case result := <-r.filling:
			r.filling = nil
			r.protected(func() { r.finishFill(ctx, result) })
		}
	}
}

// protected keeps a panic here: the job goes on collecting metrics.
func (r *sessionRecorder) protected(f func()) {
	defer func() {
		if v := recover(); v != nil {
			r.panicked(v)
		}
	}()
	f()
}

func (r *sessionRecorder) panicked(v any) {
	r.Limit("mssql:session_history_panic", 1, sessionHistoryWarnEvery).
		Errorf("session history: internal error: %v", v)
}

// record takes one sample.
func (r *sessionRecorder) record(ctx context.Context) {
	if err := r.resume(ctx); err != nil {
		r.storageFailed(ctx, err)
		return
	}

	at := time.Now()
	readCtx, cancel := context.WithTimeout(ctx, sampleTimeout)
	sample, sessions, err := r.sampler.Read(readCtx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		reason, number := mssqlfunc.ReadFailure(err)
		r.Limit("mssql:session_history_sample", 1, sessionHistoryWarnEvery).
			Warningf("session history: sample failed: %s (SQL Server error %d)", reason, number)
		r.addFailure(ctx, at, reason, number)
		return
	}

	sample.ID = strconv.FormatInt(at.UnixMicro(), 36)
	sample.Time = wallClock(at)
	gap := r.gapBefore(sample)
	sample.Interval = r.interval(sample, at, gap)
	if err := r.store(ctx, sample, sessions, gap); err != nil {
		if r.storageFailed(ctx, err) {
			r.addFailure(ctx, at, "the history could not be written", 0)
		}
		return
	}
	r.last, r.lastAt, r.failure = &sample, at, nil
	if gap != nil {
		// An interrupted write may have left an earlier version of this recovery intent.
		r.gaps = slices.DeleteFunc(r.gaps, func(g sessionhistory.Gap) bool { return g.From.Equal(gap.From) })
		delete(r.retries, gap.From.UnixMicro())
		if gap.Result == sessionhistory.GapOpen {
			r.gaps = append(r.gaps, *gap)
		}
	}
}

// resume finds out what the history holds: at the start, and when the journal was opened again. That can cost more than
// the rows of the write that failed: a damaged file leaves the history with everything in it.
func (r *sessionRecorder) resume(ctx context.Context) error {
	reopened, err := r.stream.Open(ctx)
	if err != nil || reopened {
		r.resumed, r.outdated = false, true
	}
	if err != nil || r.resumed {
		return err
	}
	// A journal scan observes cancellation between entries. A blocked filesystem call may outlive this job.
	type state struct {
		last          *sessionhistory.Sample
		gaps          []sessionhistory.Gap
		failureStored bool
		err           error
	}
	stream, from := r.stream, time.Now().Add(-r.maxAge)
	pending := r.unstored
	ready := make(chan state, 1)
	go func() {
		var result state
		defer func() {
			if v := recover(); v != nil {
				r.panicked(v)
				result.err = errors.New("internal error reading session history")
			}
			ready <- result
		}()
		result.last, result.err = stream.LastSample(ctx)
		if result.err == nil && ctx.Err() == nil {
			result.gaps, result.err = stream.OpenGaps(ctx, from)
		}
		if result.err == nil && pending != nil && ctx.Err() == nil {
			result.failureStored, result.err = hasFailure(ctx, stream, *pending)
		}
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case result := <-ready:
		if result.err != nil {
			return result.err
		}
		// Retry before another identical SQL error can be suppressed.
		if pending != nil && !result.failureStored {
			if err := r.write(ctx, func() error { return stream.AddFailure(ctx, *pending) }); err != nil {
				return err
			}
		}
		r.unstored = nil
		if r.last == nil || result.last == nil || !result.last.Time.Equal(r.last.Time) {
			r.lastAt = time.Time{}
		}
		r.last, r.gaps, r.resumed = result.last, result.gaps, true
		if len(r.retries) > 0 {
			retries := make(map[int64]gapRetry)
			for _, gap := range r.gaps {
				key := gap.From.UnixMicro()
				if retry, ok := r.retries[key]; ok {
					retries[key] = retry
				}
			}
			r.retries = retries
		}
		return nil
	}
}

// A flush can report an error after the failure row reached the journal.
func hasFailure(ctx context.Context, stream sessionStream, pending sessionhistory.Failure) (bool, error) {
	for f, err := range stream.Failures(ctx, pending.Time) {
		if err != nil {
			return false, err
		}
		if f.Time.Equal(pending.Time) && f.Reason == pending.Reason && f.ErrorNumber == pending.ErrorNumber {
			return true, nil
		}
	}
	return false, ctx.Err()
}

func (r *sessionRecorder) store(
	ctx context.Context,
	sample sessionhistory.Sample,
	sessions []sessionhistory.Session,
	gap *sessionhistory.Gap,
) error {
	return r.write(ctx, func() error {
		// The sample marker advances the recovery point. Every prefix containing it must include the gap.
		if gap != nil {
			if err := r.stream.AddGap(ctx, *gap); err != nil {
				return err
			}
		}
		return r.stream.AddSample(ctx, sample, sessions)
	})
}

// write adds rows to the history and returns when they are on disk.
func (r *sessionRecorder) write(ctx context.Context, add func() error) error {
	err := add()
	if err == nil {
		err = r.stream.Flush(ctx)
	}
	if err != nil {
		r.resumed, r.outdated = false, true
	}
	return err
}

// startFill starts to read reports for the open gaps unless that runs already or has to wait. The last sample must be
// in the history: an outage must not use up the retries, and SQL Server must not read files for nothing.
func (r *sessionRecorder) startFill(ctx context.Context) {
	now := time.Now()
	if r.filling != nil || !r.resumed || r.last == nil || r.failure != nil || now.Before(r.nextFill) ||
		ctx.Err() != nil {
		return
	}
	var gaps []sessionhistory.Gap
	for _, gap := range r.gaps {
		if now.Before(r.retries[gap.From.UnixMicro()].next) {
			continue
		}
		gaps = append(gaps, gap)
		if len(gaps) == mssqlfunc.ReportReadMaxGaps {
			break
		}
	}
	if len(gaps) == 0 {
		return
	}
	filling := make(chan gapFillResult, 1)
	r.filling, r.outdated = filling, false
	// Both read the journal when the fill needs them. The samples after a gap can name its blockers, too.
	reported, tops := r.stream.Reported(ctx, gaps[0].From), r.stream.Heads(ctx, gaps[0].From)
	go func() {
		result := gapFillResult{
			err: errors.New("internal error"),
		}
		defer func() {
			if v := recover(); v != nil {
				r.panicked(v)
				if result.gaps == nil {
					result.storageErr = errors.New("internal error reading stored reports")
				}
			}
			filling <- result
		}()
		// Reports from an interrupted fill can predate a later version of the same gap.
		result.gaps, result.storageErr = mssqlfunc.ReportGaps(gaps, reported)
		if result.storageErr == nil && ctx.Err() == nil {
			fills, err := r.fill(ctx, result.gaps)
			result.storageErr = mssqlfunc.IdentifyBlockers(fills, tops)
			result.fills, result.err = fills, err
		}
	}()
}

// finishFill stores what a fill has read and closes the gaps.
func (r *sessionRecorder) finishFill(ctx context.Context, result gapFillResult) {
	if ctx.Err() != nil || r.outdated {
		return // the gaps that the stream still has are read again
	}
	if result.storageErr != nil {
		r.fillNotStored(ctx, result.storageErr)
		return
	}
	fills := result.fills
	if result.err != nil {
		reason, number := mssqlfunc.ReadFailure(result.err)
		r.Limit("mssql:session_history_fill", 1, sessionHistoryWarnEvery).
			Warningf("session history: reading blocked process reports failed: %s (SQL Server error %d)", reason, number)
		if r.retries == nil {
			r.retries = make(map[int64]gapRetry)
		}
		now := time.Now()
		attempted := result.gaps
		var readErr *mssqlfunc.GapReadError
		if errors.As(result.err, &readErr) {
			attempted = readErr.Gaps
		}
		for _, gap := range attempted {
			key := gap.From.UnixMicro()
			retry := r.retries[key]
			if retry.failures == len(gapFillRetries) {
				fills = append(fills, gap.NotFilled("the blocked process reports could not be read: "+reason))
				continue
			}
			retry.next = now.Add(gapFillRetries[retry.failures])
			retry.failures++
			r.retries[key] = retry
		}
		if len(fills) == 0 {
			return
		}
	}
	if err := r.storeFills(ctx, fills); err != nil {
		r.fillNotStored(ctx, err)
		return
	}
	r.storageFailures, r.nextFill = 0, time.Time{}
	closed := make(map[int64]bool, len(fills))
	for _, fill := range fills {
		key := fill.From.UnixMicro()
		closed[key] = true
		delete(r.retries, key)
	}
	r.gaps = slices.DeleteFunc(r.gaps, func(gap sessionhistory.Gap) bool { return closed[gap.From.UnixMicro()] })
}

// fillNotStored leaves the gaps open, also after the last retry: the reports are still in the files of SQL Server.
func (r *sessionRecorder) fillNotStored(ctx context.Context, err error) {
	r.storageFailed(ctx, err)
	r.nextFill = time.Now().Add(gapFillRetries[min(r.storageFailures, len(gapFillRetries)-1)])
	r.storageFailures++
}

// storeFills writes the samples of all gaps before it closes the first one. A gap that stays open is read again, and
// rows in order of time need fewer files.
func (r *sessionRecorder) storeFills(ctx context.Context, fills []mssqlfunc.GapFill) error {
	return r.write(ctx, func() error {
		cutoff := wallClock(time.Now().Add(-r.maxAge))
		for i := range fills {
			fill := &fills[i]
			for _, sample := range fill.Samples {
				if sample.Time.Before(cutoff) {
					fill.Result, fill.Reason = sessionhistory.GapIncomplete, "some reports are older than the history limit"
					fill.Gap.Samples--
					continue
				}
				if err := r.stream.AddSample(ctx, sample.Sample, sample.Sessions); err != nil {
					return err
				}
			}
		}
		for _, fill := range fills {
			gap := fill.Gap
			gap.Time = wallClock(time.Now())
			if err := r.stream.AddGap(ctx, gap); err != nil {
				return err
			}
		}
		return nil
	})
}

// addFailure stores the first failure after a sample and every change of its reason.
func (r *sessionRecorder) addFailure(ctx context.Context, at time.Time, reason string, number int) {
	if r.failure != nil && r.failure.Reason == reason && r.failure.ErrorNumber == number {
		return
	}
	failure := &sessionhistory.Failure{
		Time:        wallClock(at),
		Reason:      reason,
		ErrorNumber: number,
	}
	r.failure = failure
	if err := r.write(ctx, func() error { return r.stream.AddFailure(ctx, *failure) }); err != nil {
		r.storageFailed(ctx, err)
		r.unstored = failure
	}
}

// storageFailed reports a problem with the journal. It returns false when the process or the job only ends.
func (r *sessionRecorder) storageFailed(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, eventjournal.ErrClosed) {
		return false
	}
	r.Limit("mssql:session_history_storage", 1, sessionHistoryWarnEvery).Warningf("session history: %v", err)
	return true
}

// Include reports right up to recovery. A wait can end just before the first good sample. Window assigns
// overlapping intervals only once when it combines reports with that sample.
func (r *sessionRecorder) gapBefore(sample sessionhistory.Sample) *sessionhistory.Gap {
	gap := &sessionhistory.Gap{
		Time:     sample.Time,
		To:       sample.Time,
		Server:   sample.Server,
		ServerTo: sample.ServerTime,
		Result:   sessionhistory.GapOpen,
	}
	var previous sessionhistory.Server
	switch {
	case r.last != nil:
		if sample.Time.Sub(r.last.Time) <= maxSampleDistance {
			return nil
		}
		if r.last.Threshold == sample.Threshold {
			gap.Threshold = sample.Threshold
		}
		previous = r.last.Server
		gap.From, gap.ServerFrom = r.last.Time, r.last.ServerTime
	case len(r.gaps) > 0:
		// An interrupted first write can leave just the open gap. Both
		// clocks and the server identity belong to that recovery boundary,
		// even when retention or the target changed before the restart.
		pending := r.gaps[len(r.gaps)-1]
		previous = pending.Server
		gap.From, gap.ServerFrom = pending.From, pending.ServerFrom
	default:
		// The event files of the server can go back to before the history was turned on.
		gap.From, gap.ServerFrom = sample.Time.Add(-r.maxAge), sample.ServerTime.Add(-r.maxAge)
		return gap
	}
	switch {
	case previous.Name != sample.Server.Name:
		gap.Result, gap.Reason = sessionhistory.GapNotFilled, "the job reached another server before"
	case !gap.ServerTo.After(gap.ServerFrom):
		gap.Result, gap.Reason = sessionhistory.GapNotFilled, "a clock was changed"
	}
	return gap
}

// interval is the time that the sample stands for.
func (r *sessionRecorder) interval(sample sessionhistory.Sample, at time.Time, gap *sessionhistory.Gap) time.Duration {
	if gap != nil || r.last == nil {
		return sampleEvery
	}
	elapsed := sample.Time.Sub(r.last.Time)
	if !r.lastAt.IsZero() {
		elapsed = at.Sub(r.lastAt) // a change of the clock does not matter
	}
	if elapsed <= 0 {
		return sampleEvery
	}
	return min(elapsed, maxSampleInterval)
}

// wallClock drops what the journal does not store, so that a time is the same before and after it is stored.
func wallClock(t time.Time) time.Time { return t.Round(0).Truncate(time.Microsecond) }
