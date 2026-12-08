// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"errors"
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	ownerLockName = "dns-history"
	workerTick    = 5 * time.Second
	retryInterval = 5 * time.Second
	openBudget    = 5 * time.Second
)

type worker struct {
	store      *Store
	run        *Run
	generation uint64
	start      int64
	offSince   int64
	offCut     int64
	policy     eventjournal.Policy

	absent                 bool
	storageFailed          bool
	checkpointStorageFault bool
	lease                  *filelock.Locker
	retryAt                time.Time
	writer                 streamWriter
	state                  ledger
	retained               *Retained

	last                 checkpoint
	lastEvent            int64
	losses               Losses
	oldestQueueRejection int64
	pending              uint64
	synced               uint64
	batchLatest          int64 // newest observation accepted since the last inventory
}

func (s *Store) work(startedAt int64) {
	w := worker{store: s, start: startedAt, offSince: startedAt}
	defer close(s.done)
	ticker := time.NewTicker(workerTick)
	defer ticker.Stop()

	w.ensureWriter(false)
	for {
		select {
		case m := <-s.queue:
			w.handle(m)
		case <-s.changed:
			w.reconcile()
		case q := <-s.queries:
			w.reconcile()
			q.reply <- w.coverage(q)
		case <-ticker.C:
			w.reconcile()
			if !w.run.recording() {
				w.idleCheckpoint()
			} else if w.writer == nil {
				w.ensureWriter(true)
			}
		case <-s.stop:
			w.reconcile()
			w.idleCheckpoint()
			w.closeWriter()
			if w.lease != nil {
				_ = w.lease.Unlock(ownerLockName)
			}
			return
		}
	}
}

// Snapshot the admitted messages, desired generation and end of any off period.
// Later admissions follow this cut. Release the gate before processing or doing I/O.
func (w *worker) reconcile() {
	s := w.store
	s.gate.Lock()
	count, desired := len(s.queue), s.current.Load()
	w.offCut = 0
	var skipped skippedRuns
	var sample *checkpoint
	if desired == nil {
		w.offCut = s.now().UnixMicro()
		skipped = s.skipped
		s.skipped = skippedRuns{}
	} else {
		s.claim(desired)
		sample = desired.lastSample
	}
	s.gate.Unlock()
	for range count {
		w.handle(<-s.queue)
	}
	if w.run != desired || skipped.generation != 0 {
		w.transition(desired, skipped)
	}
	if w.revokeUnqueuedProof(sample) {
		w.persist()
	}
	// Time can repeat after the run has already stopped. Earlier proof
	// for that wall range cannot describe the subsequent off period.
	if desired == nil && w.offSince != 0 && w.state.clockOverlap(w.offCut, min(w.offSince, latestEvidence(w.state.Intervals))) {
		w.persist()
	}
}

func (w *worker) handle(m message) {
	if w.run != m.run {
		w.transition(m.run, skippedRuns{})
	}
	if p := m.checkpoint; p != nil {
		w.checkpoint(*p)
	} else {
		w.write(m.event)
	}
}

func (w *worker) transition(next *Run, skipped skippedRuns) {
	if w.run != nil {
		w.refresh()
		end := w.run.end
		w.noteDrops(w.run.dropped, w.run.droppedEarliest)
		if sample := w.run.lastSample; sample != nil {
			w.revokeUnqueuedProof(sample)
			w.state.CaptureLoss.merge(w.losses.addCapture(*sample, w.last.stats))
		}
		switch {
		case end < w.last.at:
			w.state.clockOverlap(end, w.last.at)
			w.state.add(w.window(end, w.last.at, ReasonClockOverlap))
		case end > w.last.at:
			w.addWindow(end, end, ReasonNoCheckpoint)
		case w.losses != (Losses{}):
			// There is no new wall interval for the final counters. Keep
			// them as separate evidence without moving the off boundary.
			after := min(end, math.MaxInt64-1)
			if w.oldestQueueRejection > 0 {
				after = min(after, w.oldestQueueRejection)
			}
			w.state.addOverlappingLoss(w.window(after, max(after+1, end), ReasonNoCheckpoint))
		}
		w.offSince = max(w.last.at, end)
		w.persist()
	}
	w.run = next
	if next == nil {
		if skipped.generation != 0 {
			w.recordSkipped(skipped)
			w.setPolicy(skipped.policy)
			w.ensureWriter(true)
			w.persist()
		}
		return
	}
	if next.preceding.generation != 0 {
		w.recordSkipped(next.preceding)
	}
	if next.generation == w.generation+1 {
		w.recordOffUntil(next.start)
	}
	w.generation = next.generation
	w.offSince = 0
	w.last = checkpoint{at: next.start}
	w.losses = Losses{}
	w.oldestQueueRejection = 0
	w.checkpointStorageFault = false

	w.setPolicy(next.policy)
	w.ensureWriter(true)
}

func (w *worker) setPolicy(policy eventjournal.Policy) {
	if policy != w.state.Policy && finitePolicy(policy) {
		w.closeWriter()
		w.retryAt = time.Time{}
	}
	w.policy = policy
}

func (w *worker) recordSkipped(r skippedRuns) {
	w.recordOffUntil(r.after)
	w.generation = r.generation
	w.offSince = max(w.offSince, r.before)
	if r.earliestOverlap > 0 {
		w.state.clockOverlap(r.earliestOverlap, r.after)
	}
	state, reason := StateUnknown, ReasonNoCheckpoint
	if r.losses != (Losses{}) {
		state, reason = StatePartial, ReasonKnownLoss
	}
	w.state.add(Interval{AfterUsec: r.after, BeforeUsec: r.before, State: state, Reason: reason, Losses: r.losses})
	w.state.CaptureLoss.merge(r.captureLoss)
}

func (w *worker) recordOffUntil(before int64) {
	if w.offSince != 0 {
		w.state.add(Interval{AfterUsec: w.offSince, BeforeUsec: before, State: StateDisabled, Reason: ReasonDisabled})
	}
}

func (w *worker) checkpoint(p checkpoint) {
	captureLoss := w.losses.addCapture(p, w.last.stats)
	w.noteDrops(p.dropped, p.droppedEarliest)
	w.ensureWriter(true)
	w.refresh()
	reason := ReasonVerified
	if w.writer == nil || w.storageFailed || w.checkpointStorageFault {
		reason = ReasonStorage
	}
	// A pending timeout whose wall deadline predates the last sample
	// can invalidate proof even when the new wall sample has advanced.
	overlap := p.at
	if p.verifiedThrough > 0 {
		overlap = min(overlap, p.verifiedThrough)
	}
	w.state.clockOverlap(overlap, w.last.at)
	w.addWindow(p.at, p.verifiedThrough, reason)
	w.state.CaptureLoss.merge(captureLoss)
	w.last.stats, w.last.dropped = p.stats, p.dropped
	if w.persist() && !w.storageFailed {
		w.checkpointStorageFault = false
	}
}

// A full queue can prevent extending proof, but a pending timeout in that
// sample can still contradict earlier proof for a repeated wall range.
func (w *worker) revokeUnqueuedProof(sample *checkpoint) bool {
	deadline := sample.unqueuedPendingDeadline()
	return deadline > 0 && w.state.clockOverlap(deadline, min(sample.at, latestEvidence(w.state.Intervals)))
}

func (w *worker) noteDrops(total uint64, oldest int64) {
	dropped := total - w.last.dropped
	w.losses.QueueRejected += dropped
	if dropped != 0 && oldest > 0 {
		if w.oldestQueueRejection == 0 || oldest < w.oldestQueueRejection {
			w.oldestQueueRejection = oldest
		}
		w.state.clockOverlap(oldest, w.last.at)
	}
}

func (w *worker) addWindow(before, verifiedThrough int64, reason string) {
	if before <= w.last.at {
		return
	}
	window := w.window(w.last.at, before, reason)
	if window.State == StateVerified && verifiedThrough < before {
		// Account for observed loss and progress through the actual wall sample.
		// Only the prefix can certify that all due timeout rows reached storage.
		if verifiedThrough > window.AfterUsec {
			prefix := window
			prefix.BeforeUsec = verifiedThrough
			w.state.addCheckpoint(prefix)
			window.AfterUsec = verifiedThrough
		}
		window.State, window.Reason = StateUnknown, ReasonNoCheckpoint
	} else if window.State == StatePartial && verifiedThrough < before {
		// Keep loss counters on the original checkpoint, including when a
		// reader queries only the unverified suffix.
		window.PendingAfterUsec = max(window.AfterUsec, verifiedThrough)
	}
	w.state.addCheckpoint(window)
	w.last.at = before
	w.losses = Losses{}
	w.oldestQueueRejection = 0
}

func (w *worker) window(after, before int64, reason string) Interval {
	state := StateUnknown
	switch {
	case w.losses.UncertainWrites > 0:
		reason = ReasonUncertainWrites
	case w.losses != (Losses{}):
		state, reason = StatePartial, ReasonKnownLoss
	case reason == ReasonVerified:
		state = StateVerified
	}
	return Interval{
		AfterUsec:  after,
		BeforeUsec: before,
		State:      state,
		Reason:     reason,
		Losses:     w.losses,
	}
}

func (w *worker) write(e dns.Event) {
	if e.TimestampUsec <= 0 {
		w.losses.RecorderRejected++
		return
	}
	backward := e.TimestampUsec < max(w.last.at, w.lastEvent)
	if backward {
		w.state.clockOverlap(e.TimestampUsec, max(w.last.at, w.lastEvent))
	}
	w.lastEvent = e.TimestampUsec
	w.ensureWriter(true)
	if w.writer == nil {
		w.losses.RecorderRejected++
		return
	}
	err := w.writer.Write(e)
	if errors.Is(err, eventjournal.ErrQueueFull) {
		err = w.writer.Flush()
		if err == nil {
			w.synced += w.pending
			w.pending = 0
			err = w.writer.Write(e)
		}
	}
	if err != nil {
		w.losses.RecorderRejected++
		w.writerFailed()
		return
	}
	w.pending++
	w.batchLatest = max(w.batchLatest, e.TimestampUsec)
	w.state.UnverifiedOrdering = w.state.UnverifiedOrdering || backward
}

func (w *worker) idleCheckpoint() {
	w.ensureWriter(w.run != nil)
	if w.lease != nil {
		w.refresh()
		if w.run == nil {
			w.recordOffUntil(w.offCut)
			w.offSince = max(w.offSince, w.offCut)
		}
		w.persist()
	}
}
