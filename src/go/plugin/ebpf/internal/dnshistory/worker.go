// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"errors"
	"io/fs"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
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

	absent                     bool
	storageFailed              bool
	checkpointStorageFault     bool
	lease                      *filelock.Locker
	retryAt                    time.Time
	writer                     streamWriter
	state                      ledger
	retained                   *Retained
	head, tail                 sdkjournal.RootRetentionFile
	observedHead, observedTail observedEdges

	last        checkpoint
	lastEvent   int64
	losses      Losses
	pending     uint64
	synced      uint64
	confirmed   uint64
	lastWritten int64
	batchLatest int64 // newest observation accepted since the last inventory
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
	if desired == nil {
		w.offCut = s.now().UnixMicro()
		skipped = s.skipped
		s.skipped = skippedRuns{}
	} else {
		s.claim(desired)
	}
	s.gate.Unlock()
	for range count {
		w.handle(<-s.queue)
	}
	if w.run != desired || skipped.generation != 0 {
		w.transition(desired, skipped)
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
		end := w.run.end.Load()
		w.noteDrops(w.run.dropped.Load(), w.run.droppedEarliest.Load())
		if sample := w.run.lastSample.Load(); sample != nil {
			w.state.CaptureLoss.merge(w.losses.addCapture(*sample, w.last.stats))
		}
		if end < w.last.at {
			w.state.clockOverlap(end, w.last.at)
			w.state.add(w.window(end, w.last.at, ReasonClockOverlap))
		} else {
			w.addWindow(end, end, ReasonNoCheckpoint)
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
	w.confirmed = 0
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
	if r.earliestDrop > 0 && r.earliestDrop < r.after {
		w.state.clockOverlap(r.earliestDrop, r.after)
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
	w.state.clockOverlap(p.at, w.last.at)
	w.addWindow(p.at, p.verifiedThrough, reason)
	w.state.CaptureLoss.merge(captureLoss)
	w.last.stats, w.last.dropped = p.stats, p.dropped
	if w.persist() && !w.storageFailed {
		w.checkpointStorageFault = false
	}
}

func (w *worker) noteDrops(total uint64, oldest int64) {
	dropped := total - w.last.dropped
	w.losses.QueueRejected += dropped
	if dropped != 0 && oldest > 0 && oldest < w.last.at {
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
			if prefix.SyncedRows != 0 {
				prefix.LossAfterUsec, prefix.LossBeforeUsec = window.AfterUsec, before
			}
			w.state.addCheckpoint(prefix)
			window.AfterUsec, window.SyncedRows = verifiedThrough, 0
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
	w.confirmed = 0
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
		SyncedRows: w.confirmed,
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
			w.confirmed += w.pending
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
	w.lastWritten = e.TimestampUsec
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

func (w *worker) ensureWriter(create bool) {
	if w.writer != nil || w.store.now().Before(w.retryAt) {
		return
	}
	if w.lease == nil {
		if err := w.load(create); err != nil {
			w.failedStorage()
			return
		}
		if w.lease == nil {
			return
		}
	}

	policy := w.state.Policy
	if finitePolicy(w.policy) {
		policy = w.policy
	}
	if !finitePolicy(policy) {
		policy = defaultPolicy()
	}
	w.state.Policy = policy
	// Persist the policy before opening the stream. A process killed during
	// first open or reconfiguration still leaves a finite idle retention policy.
	if !w.persist() {
		w.failedStorage()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), openBudget)
	defer cancel()
	writer, err := w.store.open(ctx, policy)
	if err != nil {
		w.failedStorage()
		return
	}
	w.writer = writer
	w.absent, w.storageFailed = false, false
	w.refresh()
	if w.writer != nil {
		w.publishProof()
	}
}

func (w *worker) load(create bool) error {
	dir := w.store.dir
	exists, err := prepareStreamDir(dir, create, safefile.SyncDir)
	if err != nil {
		return err
	}
	if !exists {
		w.absent = true
		return nil
	}
	locker := filelock.New(dir)
	locked, err := locker.Lock(ownerLockName)
	if err != nil {
		return err
	}
	if !locked {
		return errors.New("DNS history recorder already owned")
	}
	state, err := readLedger(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errInvalidLedger) {
		_ = locker.Unlock(ownerLockName)
		return err
	}
	if err := pruneLedgerTemps(dir); err != nil {
		_ = locker.Unlock(ownerLockName)
		return err
	}
	if err == nil {
		last := latestEvidence(state.Intervals)
		w.lastEvent = max(w.lastEvent, last)
		state.clockOverlap(w.start, last)
		state.clockOverlap(w.state.ClockAfter, w.state.ClockBefore)
		state.CaptureLoss.merge(w.state.CaptureLoss)
		for _, bucket := range w.state.OlderLosses {
			state.addOlderLoss(bucket)
		}
		for _, evidence := range w.state.OverlappingLosses {
			state.addOverlappingLoss(evidence)
		}
		// The ledger clips intervals against the previous owner's durable evidence
		// and preserves the original ranges of overlapping loss counters.
		for _, evidence := range w.state.Intervals {
			state.add(evidence)
		}
		w.state = state
	}
	w.state.Version = stateVersion
	w.absent = false
	w.lease = locker
	w.storageFailed = false
	return nil
}

func latestEvidence(intervals []Interval) int64 {
	if len(intervals) == 0 {
		return 0
	}
	return intervals[len(intervals)-1].BeforeUsec
}

func (w *worker) persist() bool {
	if w.lease == nil {
		return false
	}
	before := w.store.now().Add(-w.state.Policy.MaxDuration).UnixMicro()
	if w.state.Policy.MaxDuration > 0 {
		w.state.prune(before)
	}
	if err := w.state.save(w.store.dir); err != nil {
		w.storageFailed = true
		w.checkpointStorageFault = w.run != nil
		return false
	}
	w.storageFailed = w.writer == nil
	if !w.storageFailed {
		w.publishProof()
	}
	return true
}

func (w *worker) publishProof() {
	for i := len(w.state.Intervals) - 1; i >= 0; i-- {
		if w.state.Intervals[i].State == StateVerified {
			w.store.verifiedThrough.Store(w.state.Intervals[i].BeforeUsec)
			return
		}
	}
	w.store.verifiedThrough.Store(0)
}

func (w *worker) failedStorage() {
	w.storageFailed = true
	w.checkpointStorageFault = w.run != nil
	w.retryAt = w.store.now().Add(retryInterval)
	w.retained = nil
}

func (w *worker) writerFailed() {
	w.failedStorage()
	w.losses.UncertainWrites += w.pending
	w.pending = 0
	w.closeWriter()
}

func (w *worker) closeWriter() {
	if w.writer != nil {
		if err := w.writer.Close(); err != nil {
			w.failedStorage()
		}
		w.writer = nil
	}
}
