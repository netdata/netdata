// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cespare/xxhash/v2"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/tickstate"
)

const (
	penaltyStep = 5
	maxPenalty  = 600
	infTries    = -1
)

// stopController coordinates stop request and completion acknowledgement.
// It is safe for repeated Stop calls and pre-start stop requests.
type stopController struct {
	stopCh    chan struct{}
	stoppedCh chan struct{}

	started atomic.Bool

	stopOnce    sync.Once
	stoppedOnce sync.Once
}

func newStopController() stopController {
	return stopController{
		stopCh:    make(chan struct{}),
		stoppedCh: make(chan struct{}),
	}
}

func (c *stopController) markStarted() {
	c.started.Store(true)
}

func (c *stopController) markStopped() {
	c.stoppedOnce.Do(func() { close(c.stoppedCh) })
}

func (c *stopController) requestStop() {
	c.stopOnce.Do(func() { close(c.stopCh) })
}

func (c *stopController) stopRequested() bool {
	select {
	case <-c.stopCh:
		return true
	default:
		return false
	}
}

func (c *stopController) stopAndWait() {
	c.requestStop()
	if !c.started.Load() {
		return
	}
	<-c.stoppedCh
}

func retryAutoDetection(autoDetectEvery, autoDetectTries int) bool {
	return autoDetectEvery > 0 && (autoDetectTries == infTries || autoDetectTries > 0)
}

func disableAutoDetection(autoDetectEvery *int) {
	*autoDetectEvery = 0
}

// keepsInitRetry reports whether an Init error keeps autodetection retries:
// only a collectorapi.TemporaryError does.
func keepsInitRetry(err error) bool {
	return collectorapi.ClassifyLifecycleError(err) == collectorapi.LifecycleErrorTemporary
}

// logDetectionFailure logs why init or check failed. After a cancellation nobody uses the result: the job manager
// told the job to stop, and itself reports a detection that took too long.
func logDetectionFailure(ctx context.Context, log *logger.Logger, stage string, err error) {
	if ctx.Err() != nil {
		log.Infof("%s canceled: %v", stage, err)
		return
	}
	log.Errorf("%s failed: %v", stage, err)
}

func sanitizeLifecycleError(sanitize func(error) error, err error) (sanitized error) {
	if err == nil || sanitize == nil {
		return err
	}
	deadline := collectorapi.RetryNotBefore(err)
	defer func() {
		if recover() != nil {
			sanitized = errors.New("jobruntime: lifecycle error sanitizer panicked")
		}
		sanitized = collectorapi.WithRetryNotBefore(sanitized, deadline)
	}()
	sanitized = sanitize(err)
	if sanitized == nil {
		return errors.New("jobruntime: lifecycle error sanitizer discarded a failure")
	}
	return sanitized
}

// LifecycleLogMessageSanitizer derives the module-logger sanitizer of a job
// from its lifecycle error sanitizer, so collector log lines follow the same
// policy as its lifecycle errors. Each line reaches the lifecycle sanitizer as
// an error. When an operand carries a dyncfg public message, that error is a
// dyncfg.PublicError with the line text as its private cause; the lifecycle
// sanitizer decides whether the public message survives.
func LifecycleLogMessageSanitizer(sanitize func(error) error) logger.MessageSanitizer {
	if sanitize == nil {
		return nil
	}
	return func(message string, operands []any) string {
		line := errors.New(message)
		if public, ok := publicOperandMessage(operands); ok {
			line = dyncfg.NewPublicError(public, line)
		}
		return sanitizeLifecycleError(sanitize, line).Error()
	}
}

// publicOperandMessage returns the public message of the first operand whose
// error chain carries one.
func publicOperandMessage(operands []any) (string, bool) {
	for _, operand := range operands {
		if err, ok := operand.(error); ok {
			if public, ok := dyncfg.PublicMessage(err); ok {
				return public, true
			}
		}
	}
	return "", false
}

func consumeAutoDetectTry(autoDetectTries *int) {
	if *autoDetectTries != infTries {
		*autoDetectTries--
	}
}

// maxCollectionSpread caps the window a job's start offset falls in. It bounds
// how long a job with a long interval waits for its first collection.
const maxCollectionSpread = time.Minute

// CollectionOffset returns the fixed start offset the job manager assigns to a
// scheduled job: a hash of its full name below min(updateEvery, 1 minute). The
// offset stays the same while the name and the interval do.
func CollectionOffset(fullName string, updateEvery int) time.Duration {
	if updateEvery <= 0 {
		return 0
	}
	window := min(time.Duration(updateEvery)*time.Second, maxCollectionSpread)
	return time.Duration(xxhash.Sum64String(fullName) % uint64(window))
}

func penaltyFromRetries(retries, updateEvery int) int {
	v := retries / penaltyStep * penaltyStep * updateEvery / 2
	if v > maxPenalty {
		return maxPenalty
	}
	return v
}

type collectionTick struct {
	clock   int
	at      time.Time
	retries int // retry state when broadcast, used only to report missed ticks
}

// collectionDelay is owned by a single job loop and allocates its timer on demand.
type collectionDelay struct {
	timer *time.Timer
}

func (d *collectionDelay) wait(ctx context.Context, stop <-chan struct{}, deadline time.Time) bool {
	if delay := time.Until(deadline); delay > 0 {
		if d.timer == nil {
			d.timer = time.NewTimer(delay)
		} else {
			d.timer.Reset(delay)
		}
		select {
		case <-ctx.Done():
			return false
		case <-stop:
			return false
		case <-d.timer.C:
		}
	}

	// Cancellation and the deadline can become ready on the same select.
	select {
	case <-ctx.Done():
		return false
	case <-stop:
		return false
	default:
		return true
	}
}

func (d *collectionDelay) stop() {
	if d.timer != nil {
		d.timer.Stop()
	}
}

// collectionTicks delivers scheduler ticks to one job loop. A job's offset
// splits into whole ticks (phase), which select the ticks it collects on, and a
// sub-second delay after such a tick. Jobs with an offset retain each tick only
// while its deadline is live; zero-offset jobs use unbuffered delivery.
type collectionTicks struct {
	phase  int
	delay  time.Duration
	direct chan collectionTick

	wake    chan struct{}
	mu      sync.Mutex
	pending []collectionTick
}

func newCollectionTicks(offset time.Duration) collectionTicks {
	if offset <= 0 {
		return collectionTicks{
			direct: make(chan collectionTick),
		}
	}
	return collectionTicks{
		phase: int(offset / time.Second),
		delay: offset % time.Second,
		wake:  make(chan struct{}, 1),
		// A deadline is less than one tick away: the queue holds the current
		// tick, the next one, and one more when broadcasts bunch up.
		pending: make([]collectionTick, 0, 3),
	}
}

func (q *collectionTicks) hasOffset() bool {
	return q.direct == nil
}

// due reports whether the job collects on clock. The phase moves the job's
// ticks within the period; the retry penalty lengthens the period.
func (q *collectionTicks) due(clock, updateEvery, retries int) bool {
	return (clock-q.phase)%(updateEvery+penaltyFromRetries(retries, updateEvery)) == 0
}

func (q *collectionTicks) send(
	tick collectionTick,
	functionOnly bool,
	updateEvery int,
	retries int,
	tracker *tickstate.SkipTracker,
	log *logger.Logger,
) {
	if functionOnly {
		return
	}
	if !q.hasOffset() {
		select {
		case q.direct <- tick:
		default:
			if q.due(tick.clock, updateEvery, retries) {
				logSkippedCollection(tracker.MarkSkipped(), log, updateEvery, tick.at)
			}
		}
		return
	}

	// A running collection can change the retry cadence. Keep all live
	// heartbeats and let the job choose its next eligible tick when free.
	broadcastAt := tick.at
	tick.at = broadcastAt.Add(q.delay)
	tick.retries = retries
	var skipped tickstate.SkipSnapshot
	var skippedAt time.Time
	q.mu.Lock()
	expired := 0
	for _, previous := range q.pending {
		if !previous.at.Before(broadcastAt) {
			break
		}
		if q.due(previous.clock, updateEvery, previous.retries) {
			skipped = tracker.MarkSkipped()
			skippedAt = previous.at
		}
		expired++
	}
	q.pending = append(slices.Delete(q.pending, 0, expired), tick)
	q.notify()
	q.mu.Unlock()
	if skipped.Count > 0 {
		logSkippedCollection(skipped, log, updateEvery, skippedAt)
	}
}

func (q *collectionTicks) wait(ctx context.Context, stop <-chan struct{}) (collectionTick, bool) {
	for {
		select {
		case <-ctx.Done():
			return collectionTick{}, false
		case <-stop:
			return collectionTick{}, false
		case tick := <-q.direct:
			return tick, true
		case <-q.wake:
			q.mu.Lock()
			if len(q.pending) == 0 {
				q.mu.Unlock()
				continue
			}
			tick := q.pending[0]
			q.pending = slices.Delete(q.pending, 0, 1)
			if len(q.pending) > 0 {
				q.notify()
			}
			q.mu.Unlock()
			return tick, true
		}
	}
}

// notify coalesces notifications. The pending slice, guarded by mu, carries the ticks.
func (q *collectionTicks) notify() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// skipOverlapping drops a tick if the preceding run was still active at its
// scheduled start. Report the skip using the retry cadence at broadcast.
func (q *collectionTicks) skipOverlapping(
	tick collectionTick,
	finished time.Time,
	updateEvery int,
	tracker *tickstate.SkipTracker,
	log *logger.Logger,
) bool {
	if !finished.After(tick.at) {
		return false
	}
	if q.due(tick.clock, updateEvery, tick.retries) {
		logSkippedCollection(tracker.MarkSkipped(), log, updateEvery, tick.at)
	}
	return true
}

func logSkippedCollection(skip tickstate.SkipSnapshot, log *logger.Logger, updateEvery int, at time.Time) {
	if skip.RunStarted.IsZero() {
		log.Infof("skipping data collection: waiting for first collection to start (interval %ds)", updateEvery)
		return
	}
	elapsed := max(0, at.Sub(skip.RunStarted))
	if skip.Count >= 2 {
		log.Warningf(
			"skipping data collection: previous run is still in progress for %s (skipped %d times in a row, interval %ds)",
			elapsed,
			skip.Count,
			updateEvery,
		)
		return
	}
	log.Infof("skipping data collection: previous run is still in progress for %s (interval %ds)", elapsed, updateEvery)
}

func markRunStartWithResumeLog(skipTracker *tickstate.SkipTracker, log *logger.Logger) {
	resume := skipTracker.MarkRunStart(time.Now())
	if resume.Skipped == 0 {
		return
	}
	if resume.RunStopped.IsZero() || resume.RunStarted.IsZero() {
		log.Infof("data collection resumed (skipped %d times)", resume.Skipped)
		return
	}
	log.Infof("data collection resumed after %s (skipped %d times)", resume.RunStopped.Sub(resume.RunStarted), resume.Skipped)
}
