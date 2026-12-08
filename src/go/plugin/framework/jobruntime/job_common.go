// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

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

func shouldCollectWithPenalty(clock, updateEvery, retries int) bool {
	return clock%(updateEvery+penaltyFromRetries(retries, updateEvery)) == 0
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

func newCollectionTicks(offset time.Duration) chan collectionTick {
	if offset > 0 {
		// Retain the one-second heartbeats whose offset deadlines may still
		// be ahead. A late broadcast can be close to the next aligned tick.
		return make(chan collectionTick, int(offset/time.Second)+2)
	}
	return make(chan collectionTick)
}

func enqueueTickWithSkipLog(
	tick chan collectionTick,
	next collectionTick,
	functionOnly bool,
	updateEvery int,
	retries int,
	offset time.Duration,
	skipTracker *tickstate.SkipTracker,
	log *logger.Logger,
) {
	if offset > 0 {
		if functionOnly {
			return
		}
		next.at = next.at.Add(offset)
		next.retries = retries

		// The collection in progress can change the retry cadence. Retain
		// raw ticks and let the job check eligibility after that run settles.
		select {
		case tick <- next:
			return
		default:
		}
		select {
		case previous := <-tick:
			if shouldCollectWithPenalty(previous.clock, updateEvery, previous.retries) {
				logSkippedCollection(skipTracker, log, updateEvery, previous.at)
			}
		default:
		}
	}
	select {
	case tick <- next:
	default:
		if !functionOnly && shouldCollectWithPenalty(next.clock, updateEvery, retries) {
			logSkippedCollection(skipTracker, log, updateEvery, next.at)
		}
	}
}

// skipOverlappingCollection drops a tick if the preceding run was still active
// at its scheduled start. Report the skip using the retry cadence at broadcast.
func skipOverlappingCollection(tick collectionTick, finished time.Time, updateEvery int, tracker *tickstate.SkipTracker, log *logger.Logger) bool {
	if !finished.After(tick.at) {
		return false
	}
	if shouldCollectWithPenalty(tick.clock, updateEvery, tick.retries) {
		logSkippedCollection(tracker, log, updateEvery, tick.at)
	}
	return true
}

func logSkippedCollection(skipTracker *tickstate.SkipTracker, log *logger.Logger, updateEvery int, at time.Time) {
	skip := skipTracker.MarkSkipped()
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
