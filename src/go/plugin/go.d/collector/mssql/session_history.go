// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	sampleEvery   = 10 * time.Second
	sampleTimeout = 5 * time.Second // for all reads of a sample

	// A sample stands for the time since the previous one. That bridges one missed sample.
	maxSampleInterval = 2 * sampleEvery
	// Samples further apart than this have a gap between them.
	maxSampleDistance = 25 * time.Second

	sessionHistoryWarnEvery = time.Hour
)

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
	defer stream.Release()

	recorder := &sessionRecorder{
		Logger: c.Logger,
		sampler: mssqlfunc.NewSessionSampler(db, func(version string, edition int) mssqlfunc.ServerInfo {
			return newServerInfo(version, edition).forDiagnostics()
		}),
		stream: stream,
		maxAge: policy.MaxDuration,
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
	AddSample(context.Context, sessionhistory.Sample, []sessionhistory.Session) error
	AddFailure(context.Context, sessionhistory.Failure) error
	AddGap(context.Context, sessionhistory.Gap) error
	Flush(context.Context) error

	LastSample(context.Context) (*sessionhistory.Sample, error)
	OpenGaps(ctx context.Context, from time.Time) ([]sessionhistory.Gap, error)
}

// sessionRecorder takes samples and notes the times without them.
type sessionRecorder struct {
	*logger.Logger
	sampler sessionSampler
	stream  sessionStream
	maxAge  time.Duration

	resumed bool // what the stream holds from before is known
	last    *sessionhistory.Sample
	lastAt  time.Time               // of the last sample, with the monotonic clock; zero when an earlier run took it
	failure *sessionhistory.Failure // the last one stored since the last sample
	gaps    []sessionhistory.Gap    // still to fill, in order of time
}

func (r *sessionRecorder) run(ctx context.Context) {
	ticker := time.NewTicker(sampleEvery)
	defer ticker.Stop()
	for {
		r.record(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// record takes one sample. A panic stays here: the job keeps collecting metrics.
func (r *sessionRecorder) record(ctx context.Context) {
	defer func() {
		if v := recover(); v != nil {
			r.Limit("mssql:session_history_panic", 1, sessionHistoryWarnEvery).
				Errorf("session history: sample failed: %v", v)
		}
	}()
	if !r.resumed {
		if err := r.resume(ctx); err != nil {
			r.storageFailed(ctx, err)
			return
		}
		r.resumed = true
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
	if gap != nil && gap.Result == sessionhistory.GapOpen {
		r.gaps = append(r.gaps, *gap)
	}
}

// resume finds out where an earlier run stopped.
func (r *sessionRecorder) resume(ctx context.Context) error {
	last, err := r.stream.LastSample(ctx)
	if err != nil {
		return err
	}
	gaps, err := r.stream.OpenGaps(ctx, time.Now().Add(-r.maxAge))
	if err != nil {
		return err
	}
	r.last, r.gaps = last, slices.Clone(gaps)
	return nil
}

func (r *sessionRecorder) store(
	ctx context.Context,
	sample sessionhistory.Sample,
	sessions []sessionhistory.Session,
	gap *sessionhistory.Gap,
) error {
	if err := r.stream.AddSample(ctx, sample, sessions); err != nil {
		return err
	}
	if gap != nil {
		if err := r.stream.AddGap(ctx, *gap); err != nil {
			return err
		}
	}
	return r.stream.Flush(ctx)
}

// addFailure stores the first failure after a sample and every change of its reason.
func (r *sessionRecorder) addFailure(ctx context.Context, at time.Time, reason string, number int) {
	if r.failure != nil && r.failure.Reason == reason && r.failure.ErrorNumber == number {
		return
	}
	failure := sessionhistory.Failure{
		Time:        wallClock(at),
		Reason:      reason,
		ErrorNumber: number,
	}
	err := r.stream.AddFailure(ctx, failure)
	if err == nil {
		err = r.stream.Flush(ctx)
	}
	if err != nil {
		r.storageFailed(ctx, err)
		return
	}
	r.failure = &failure
}

// storageFailed reports a problem with the journal. It returns false when the process or the job only ends.
func (r *sessionRecorder) storageFailed(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, eventjournal.ErrClosed) {
		return false
	}
	r.Limit("mssql:session_history_storage", 1, sessionHistoryWarnEvery).Warningf("session history: %v", err)
	return true
}

// gapBefore returns the time without samples before this one, if there is any. It ends where the interval of the
// sample begins, so that no time counts twice.
func (r *sessionRecorder) gapBefore(sample sessionhistory.Sample) *sessionhistory.Gap {
	gap := &sessionhistory.Gap{
		Time:     sample.Time,
		To:       sample.Time.Add(-sampleEvery),
		Server:   sample.Server,
		ServerTo: sample.ServerTime.Add(-sampleEvery),
		Result:   sessionhistory.GapOpen,
	}
	if r.last == nil {
		// The event files of the server can go back to before the history was turned on.
		gap.From, gap.ServerFrom = sample.Time.Add(-r.maxAge), sample.ServerTime.Add(-r.maxAge)
		return gap
	}
	if sample.Time.Sub(r.last.Time) <= maxSampleDistance {
		return nil
	}
	gap.From, gap.ServerFrom = r.last.Time, r.last.ServerTime
	switch {
	case r.last.Server.Name != sample.Server.Name:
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
