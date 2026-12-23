// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"iter"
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
	defer stream.Release()

	serverInfo := func(version string, edition int) mssqlfunc.ServerInfo {
		return newServerInfo(version, edition).forDiagnostics()
	}
	recorder := &sessionRecorder{
		Logger:  c.Logger,
		sampler: mssqlfunc.NewSessionSampler(db, serverInfo),
		stream:  stream,
		maxAge:  policy.MaxDuration,
		fill: func(ctx context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
			// Its reads can take long, so they must not use the connection of the samples.
			db, err := c.newConnectionPool()
			if err != nil {
				return nil, err
			}
			defer func() { _ = db.Close() }()
			eventSession := c.Functions.SessionHistory.BlockedProcessSessionName()
			return mssqlfunc.NewGapFiller(db, serverInfo, eventSession).Fill(ctx, gaps)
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
	Reported(ctx context.Context, from time.Time) iter.Seq2[sessionhistory.StoredSession, error]
}

// sessionRecorder takes samples, notes the times without them and fills these with what SQL Server reported.
type sessionRecorder struct {
	*logger.Logger
	sampler sessionSampler
	stream  sessionStream
	maxAge  time.Duration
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
	// Since the last fill that worked.
	readFailures, storageFailures int
	nextFill                      time.Time
}

type gapFillResult struct {
	gaps  []mssqlfunc.ReportGap // of the attempt
	fills []mssqlfunc.GapFill
	err   error
	// storageErr is a problem with the journal. SQL Server was not asked then.
	storageErr error
}

func (r *sessionRecorder) run(ctx context.Context) {
	ticker := time.NewTicker(sampleEvery)
	defer ticker.Stop()
	defer func() {
		if r.filling != nil {
			<-r.filling // it ends with ctx
		}
	}()
	r.protected(func() { r.record(ctx) })
	for {
		r.startFill(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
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
	if gap != nil && gap.Result == sessionhistory.GapOpen {
		// A write that failed can have stored a shorter version of this gap.
		r.gaps = slices.DeleteFunc(r.gaps, func(g sessionhistory.Gap) bool { return g.From.Equal(gap.From) })
		r.gaps = append(r.gaps, *gap)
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
	last, err := r.stream.LastSample(ctx)
	if err != nil {
		return err
	}
	gaps, err := r.stream.OpenGaps(ctx, time.Now().Add(-r.maxAge))
	if err != nil {
		return err
	}
	// A failed write can leave its sample without the gap before it, so a sample newer than the known one does not count.
	if r.last == nil || last == nil || last.Time.Before(r.last.Time) {
		r.last, r.lastAt = last, time.Time{}
	}
	r.gaps, r.resumed = slices.Clone(gaps), true
	return nil
}

func (r *sessionRecorder) store(
	ctx context.Context,
	sample sessionhistory.Sample,
	sessions []sessionhistory.Session,
	gap *sessionhistory.Gap,
) error {
	return r.write(ctx, func() error {
		if err := r.stream.AddSample(ctx, sample, sessions); err != nil || gap == nil {
			return err
		}
		return r.stream.AddGap(ctx, *gap)
	})
}

// write adds rows to the history, after the failure that is still to write, and returns when they are on disk.
func (r *sessionRecorder) write(ctx context.Context, add func() error) error {
	err := r.addAndFlush(ctx, add)
	if err != nil {
		r.resumed, r.outdated = false, true
	}
	return err
}

func (r *sessionRecorder) addAndFlush(ctx context.Context, add func() error) error {
	if r.unstored != nil {
		if err := r.stream.AddFailure(ctx, *r.unstored); err != nil {
			return err
		}
	}
	if err := add(); err != nil {
		return err
	}
	if err := r.stream.Flush(ctx); err != nil {
		return err
	}
	r.unstored = nil
	return nil
}

// startFill starts to read reports for the open gaps unless that runs already or has to wait. The last sample must be
// in the history: an outage must not use up the retries, and SQL Server must not read files for nothing.
func (r *sessionRecorder) startFill(ctx context.Context) {
	if r.filling != nil || !r.resumed || len(r.gaps) == 0 || r.failure != nil || time.Now().Before(r.nextFill) {
		return
	}
	gaps, filling := slices.Clone(r.gaps), make(chan gapFillResult, 1)
	r.filling, r.outdated = filling, false
	go func() {
		result := gapFillResult{
			err: errors.New("internal error"),
		}
		defer func() {
			if v := recover(); v != nil {
				r.panicked(v)
			}
			filling <- result
		}()
		result.gaps, result.storageErr = mssqlfunc.ReportGaps(gaps, r.stream.Reported(ctx, gaps[0].Time))
		if result.storageErr == nil {
			result.fills, result.err = r.fill(ctx, result.gaps)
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
		if r.readFailures < len(gapFillRetries) {
			r.nextFill = time.Now().Add(gapFillRetries[r.readFailures])
			r.readFailures++
			return
		}
		for _, gap := range result.gaps {
			fills = append(fills, gap.NotFilled("the blocked process reports could not be read: "+reason))
		}
	}
	if err := r.storeFills(ctx, fills); err != nil {
		r.fillNotStored(ctx, err)
		return
	}
	r.readFailures, r.storageFailures, r.nextFill = 0, 0, time.Time{}
	r.gaps = slices.DeleteFunc(r.gaps, func(gap sessionhistory.Gap) bool {
		return slices.ContainsFunc(fills, func(fill mssqlfunc.GapFill) bool { return fill.From.Equal(gap.From) })
	})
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
		for _, fill := range fills {
			for _, sample := range fill.Samples {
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
		if r.unstored == nil {
			r.unstored = failure
		}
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
	if r.last != nil && r.last.Threshold == sample.Threshold {
		gap.Threshold = sample.Threshold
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
