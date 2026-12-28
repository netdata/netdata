// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"errors"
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
	store *Store
	run   *Run

	absent        bool
	storageFailed bool
	writeFault    bool
	policy        eventjournal.Policy
	stored        storedPolicy
	lease         *filelock.Locker
	retryAt       time.Time
	writer        streamWriter

	retained          *eventjournal.Retained
	latestWrite       int64
	retentionBaseline bool

	receipt recordingReceipt
	pending uint64

	proof            Proof
	epoch            uint64
	checkedRevision  uint64
	lastAt           int64
	safeAfter        int64
	gapReason        string
	gapAfter         int64
	earliestRejected int64
	lastRejected     int64
}

func (s *Store) work() {
	w := worker{store: s}
	defer close(s.done)
	defer func() {
		s.shutdownErr = errors.Join(s.shutdownErr, w.closeWriter())
		if w.lease != nil {
			_ = w.lease.Unlock(ownerLockName)
		}
	}()
	ticker := time.NewTicker(workerTick)
	defer ticker.Stop()

	w.ensureWriter(false)
	for {
		select {
		case req := <-s.incoming:
			finish := req.kind == recordFinish
			req.reply <- w.applyRecord(req)
			if finish {
				return
			}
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
				w.refresh()
			}
		case <-s.stop:
			w.reconcile()
			s.shutdownErr = w.refresh()
			return
		}
		// An idle poll or query may acquire or lose storage without a recording frame.
		if s.incoming != nil {
			s.gate.Lock()
			s.ready = w.available()
			s.gate.Unlock()
		}
	}
}

func (w *worker) available() bool {
	return !w.storageFailed && (w.writer != nil || w.absent && w.run == nil)
}

// Snapshot the admitted prefix and desired generation together. Release the
// admission gate before processing any work or doing I/O.
func (w *worker) reconcile() {
	s := w.store
	s.gate.Lock()
	count, desired, policy := len(s.queue), s.current.Load(), s.policy
	if desired == nil {
		s.sampleOff(s.now().UnixMicro())
	}
	s.gate.Unlock()
	for range count {
		w.handle(<-s.queue)
	}
	if w.run != desired {
		w.transition(desired)
	}
	w.setPolicy(policy)
	w.ensureWriter(desired != nil || finitePolicy(policy))
}

func (w *worker) handle(m message) {
	if w.run != m.run {
		w.transition(m.run)
	}
	if p := m.checkpoint; p != nil {
		w.checkpoint(*p)
	} else {
		w.write(m.event)
	}
}

func (w *worker) transition(next *Run) {
	w.run = next
	w.latestWrite = 0
	w.proof = Proof{}
	w.checkedRevision = 0
	w.writeFault = false
	w.gapReason = ReasonNoCheckpoint
	w.gapAfter, w.earliestRejected, w.lastRejected = 0, 0, 0
	w.lastAt, w.safeAfter = 0, 0
	if next == nil {
		return
	}
	w.lastAt = next.start
	w.safeAfter = next.safeAfter
	w.setPolicy(next.policy)
	w.ensureWriter(true)
}

func (w *worker) setPolicy(policy eventjournal.Policy) {
	if !finitePolicy(policy) || policy == w.policy {
		return
	}
	w.policy = policy
	if policy != w.stored.Policy {
		// If closing a writer applies retention, the next inventory starts a
		// baseline. A generation transition has already discarded its proof.
		w.closeWriter()
		w.retryAt = time.Time{}
	}
}

func (w *worker) checkpoint(p checkpoint) {
	priorAt := w.lastAt
	w.lastAt = max(w.lastAt, p.at)
	w.checkedRevision = p.revision
	if reason := p.gap.why(); reason != "" {
		gapStart := priorAt
		recoverAt := max(p.at, p.gap.recoverAt)
		if p.gap.clockThrough > 0 {
			// A query or reply can first observe the repeat between checkpoints.
			gapStart = p.gap.clockFrom
			recoverAt = max(recoverAt, afterUsec(p.gap.clockThrough))
		} else if p.gap.firstRejectedDeadline > 0 {
			// A pending timeout can be due before the previous wall sample.
			gapStart = min(gapStart, p.gap.firstRejectedDeadline)
		}
		w.breakWindow(reason, gapStart, recoverAt)
		// Keep the earliest and most recently reported dropped deadlines.
		// Neither establishes loss between them or moves the clock repeat.
		if at := p.gap.firstRejectedDeadline; reason == ReasonClockOverlap && at > 0 && at < w.gapAfter {
			w.lastRejected = at
			if w.earliestRejected == 0 || at < w.earliestRejected {
				w.earliestRejected = at
			}
		}
	}
	w.ensureWriter(true)
	w.refresh()
	if w.storageFailed || w.writer == nil || !w.run.recording() {
		return
	}
	if w.writeFault {
		// The first clean flush establishes a new baseline. A rejected or
		// uncertain write can belong anywhere in the preceding batch.
		w.breakWindow(ReasonUncertainWrites, priorAt, max(w.lastAt, afterUsec(w.latestWrite)))
		w.writeFault = false
		return
	}
	if p.verifiedThrough > w.safeAfter {
		w.proof = Proof{
			generation: w.run.generation,
			revision:   p.revision,
			epoch:      w.epoch,
			after:      w.safeAfter,
			before:     p.verifiedThrough,
		}
		w.publishProof()
	}
}

func (w *worker) breakWindow(reason string, gapAfter, safeAfter int64) {
	w.resetWindow(reason, gapAfter, safeAfter)
	w.publishProof()
}

func (w *worker) resetWindow(reason string, gapAfter, safeAfter int64) {
	w.epoch++
	// Consecutive samples of the same repeat must not move its start forward.
	if reason == ReasonClockOverlap && w.gapReason == reason && gapAfter < w.safeAfter {
		gapAfter = min(gapAfter, w.gapAfter)
	} else {
		w.earliestRejected, w.lastRejected = 0, 0
	}
	w.safeAfter = max(w.safeAfter, safeAfter)
	w.gapReason, w.gapAfter = reason, gapAfter
	w.proof = Proof{}
}

func (w *worker) publishProof() {
	s := w.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.Load() == w.run {
		s.proof = w.proof
	}
}

func (w *worker) write(e dns.Event) bool {
	if e.TimestampUsec <= 0 {
		return false // Admission records the rejection in the next checkpoint.
	}
	w.ensureWriter(true)
	var err error
	if w.writer != nil {
		err = w.enqueue(e)
	}
	// The inventory during enqueue covers only preceding events. Include
	// this timestamp in the recovery guard even if the write failed.
	w.latestWrite = max(w.latestWrite, e.TimestampUsec)
	if w.writer == nil {
		w.writeFault = true
		return false
	}
	if err != nil {
		w.writerFailed()
		return false
	}
	w.pending++
	return true
}

func (w *worker) enqueue(e dns.Event) error {
	err := w.writer.Write(e)
	if !errors.Is(err, eventjournal.ErrQueueFull) {
		return err
	}
	// The asynchronous writer often needs only a few slots. Give it one
	// chance to drain before forcing a disk sync. Only the owner waits.
	time.Sleep(2 * time.Millisecond)
	if err = w.writer.Write(e); !errors.Is(err, eventjournal.ErrQueueFull) {
		return err
	}
	// Use a required sync to settle outstanding events as well. Queue full
	// guarantees the rejected event was never handed to the writer.
	w.refresh()
	if w.writer == nil {
		return err
	}
	return w.writer.Write(e)
}
