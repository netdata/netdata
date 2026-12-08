// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"math"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Run owns capture admission for one DNS job generation.
type Run struct {
	store      *Store
	generation uint64
	start      int64
	policy     eventjournal.Policy
	startup    bool

	// Admission and retirement hold Store.gate. The worker reads active
	// admission state under that gate or after the retired run is handed off.
	dropped                   uint64
	droppedEarliest           int64
	rejectedCheckpointOverlap int64 // earliest wall sample or pending deadline from a rejected checkpoint
	end                       int64
	lastSample                *checkpoint
	tracked                   bool        // protected by Store.gate
	preceding                 skippedRuns // immutable after the first queued message or worker claim
}

// Consecutive runs that ended without the worker seeing them share one
// bounded aggregate. It belongs to the next claimed run, or to the off
// transition if the worker catches up before any new run starts.
type skippedRuns struct {
	generation      uint64
	after, before   int64
	earliestOverlap int64
	losses          Losses
	captureLoss     captureLossHorizon
	policy          eventjournal.Policy
}

type message struct {
	run        *Run
	event      dns.Event
	checkpoint *checkpoint
}

type checkpoint struct {
	queued             bool
	at                 int64
	verifiedThrough    int64
	socketStatsThrough int64
	stats              dns.Stats
	dropped            uint64
	droppedEarliest    int64
	unqueuedOverlap    int64
}

func (p checkpoint) overlapStart() int64 {
	if p.verifiedThrough > 0 {
		return min(p.at, p.verifiedThrough)
	}
	return p.at
}

// Called under the admission gate or after retirement.
func (r *Run) earliestUnqueuedOverlap() int64 {
	earliest := r.rejectedCheckpointOverlap
	if r.droppedEarliest > 0 && (earliest == 0 || r.droppedEarliest < earliest) {
		return r.droppedEarliest
	}
	return earliest
}

// BeginStartup records a gap until capture starts, history is turned off,
// or the process exits. An operational failure leaves the gap open for retry.
func (s *Store) BeginStartup(policy eventjournal.Policy) *Run {
	return s.begin(&Run{store: s, policy: policy, startup: true})
}

// BeginCapture attaches the recorder before establishing the checkpoint baseline.
// The caller keeps packet reads and snapshots stopped until it returns.
func (s *Store) BeginCapture(ctx context.Context, policy eventjournal.Policy, attach func(dns.HistorySink)) (*Run, error) {
	run := &Run{store: s, policy: policy}
	attach(run)
	if err := ctx.Err(); err != nil {
		attach(nil)
		return nil, err
	}
	return s.begin(run), nil
}

func (s *Store) begin(run *Run) *Run {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.beginLocked(run)
}

func (s *Store) beginLocked(run *Run) *Run {
	if s.closed {
		return run
	}
	now := s.now().UnixMicro()
	s.generation++
	run.generation, run.start = s.generation, now
	if old := s.current.Swap(run); old != nil {
		s.retire(old, now)
	}
	s.notify()
	return run
}

// Record runs synchronously under the capture lock. The transaction contains
// only value fields and an immutable parsed DNS name.
func (r *Run) Record(e dns.Event) {
	r.offer(message{run: r, event: e})
}

// Checkpoint queues the wall sample and the proof boundary supplied by capture.
func (r *Run) Checkpoint(sample dns.HistoryCheckpoint) {
	r.offer(message{
		run: r,
		checkpoint: &checkpoint{
			at:                 sample.AtUsec,
			verifiedThrough:    sample.VerifiedThroughUsec,
			socketStatsThrough: sample.SocketStatsThroughUsec,
			stats:              sample.Stats,
		},
	})
}

func (r *Run) offer(m message) {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.Load() != r {
		return
	}
	if m.checkpoint != nil {
		m.checkpoint.dropped = r.dropped
		m.checkpoint.droppedEarliest = r.droppedEarliest
		if previous := r.lastSample; previous != nil && !previous.queued {
			// Its cumulative socket losses remain outstanding, even if the wall
			// clock has moved back since the rejected statistics sample.
			m.checkpoint.socketStatsThrough = max(m.checkpoint.socketStatsThrough, previous.socketStatsThrough)
		}
		r.lastSample = m.checkpoint
	}
	// All producers hold gate. The worker can only make more space, so
	// publishing a new run's control evidence before the send is safe.
	if len(s.queue) < cap(s.queue) {
		s.claim(r)
		if m.checkpoint != nil {
			m.checkpoint.queued = true
			m.checkpoint.unqueuedOverlap = r.earliestUnqueuedOverlap()
			r.droppedEarliest = 0
			r.rejectedCheckpointOverlap = 0
		}
		s.queue <- m
	} else if m.checkpoint != nil {
		boundary := m.checkpoint.overlapStart()
		if boundary > 0 && (r.rejectedCheckpointOverlap == 0 || boundary < r.rejectedCheckpointOverlap) {
			r.rejectedCheckpointOverlap = boundary
		}
	} else {
		r.dropped++
		old := r.droppedEarliest
		if m.event.TimestampUsec > 0 && (old == 0 || m.event.TimestampUsec < old) {
			r.droppedEarliest = m.event.TimestampUsec
		}
	}
}

func (s *Store) claim(r *Run) {
	if !r.tracked {
		r.tracked = true
		r.preceding = s.skipped
		s.skipped = skippedRuns{}
	}
}

func (s *Store) retire(r *Run, end int64) {
	r.end = end
	if r.tracked {
		return
	}
	missed := &s.skipped
	after, before := min(r.start, end), max(r.start, end)
	if before == after && before < math.MaxInt64 {
		before++
	}
	if missed.generation == 0 || after < missed.after {
		missed.after = after
	}
	missed.before = max(missed.before, before)
	missed.generation, missed.policy = r.generation, r.policy
	missed.losses.QueueRejected += r.dropped
	if earliest := r.earliestUnqueuedOverlap(); earliest > 0 && (missed.earliestOverlap == 0 || earliest < missed.earliestOverlap) {
		missed.earliestOverlap = earliest
	}
	if sample := r.lastSample; sample != nil {
		missed.captureLoss.merge(missed.losses.addCapture(*sample, dns.Stats{}))
	}
}

func (r *Run) recording() bool { return r != nil && !r.startup }

// EndStartup establishes the off state when the job runs with history disabled.
func (s *Store) EndStartup() {
	if run := s.current.Load(); run != nil && run.startup {
		run.End()
	}
}

// AwaitRetry keeps coverage unknown if capture attached but startup timed out.
// The failed attempt can only replace its own generation.
func (r *Run) AwaitRetry() {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.Load() == r {
		s.beginLocked(&Run{store: s, policy: r.policy, startup: true})
	}
}

// End closes this generation's admission without waiting for storage.
func (r *Run) End() {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.CompareAndSwap(r, nil) {
		s.retire(r, s.now().UnixMicro())
		s.notify()
	}
}
