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
	safeAfter  int64
	policy     eventjournal.Policy
	startup    bool

	// These fields are protected by Store.gate. Checkpoints copy their
	// outstanding guard into the queue before clearing it for the next sample.
	revision  uint64
	last      checkpoint
	lastReply int64
	wallHigh  int64
	queryHigh int64
	gap       captureGap
}

type message struct {
	admitted   uint64
	run        *Run
	event      dns.Event
	checkpoint *checkpoint
}

type checkpoint struct {
	at              int64
	verifiedThrough int64
	stats           captureCounters
	revision        uint64
	gap             captureGap
}

type captureCounters struct {
	socketDrops, pendingSkips, reassemblyDiscards uint64
}

type captureGap struct {
	clockFrom, clockThrough int64
	firstRejectedDeadline   int64
	recoverAt               int64
	reason                  string
}

func (g *captureGap) note(reason string, recoverAt int64) {
	if g.reason == "" || recoverAt >= g.recoverAt {
		g.reason = reason
	}
	g.recoverAt = max(g.recoverAt, recoverAt)
}

func (g captureGap) why() string {
	if g.clockThrough > 0 {
		return ReasonClockOverlap
	}
	return g.reason
}

func afterUsec(at int64) int64 {
	return min(at, math.MaxInt64-1) + 1
}

func afterQueryDeadline(at int64) int64 {
	const width = dns.QueryTimeoutUsec + 1
	return min(at, math.MaxInt64-width) + width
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
	if old := s.current.Load(); old != nil {
		s.retire(old, now)
	}
	s.generation++
	run.generation, run.start, run.wallHigh = s.generation, now, now
	// A question whose start was outside this capture can still complete on
	// its timeout deadline. Also exclude wall times revisited by a later run.
	run.safeAfter = max(afterQueryDeadline(now), afterUsec(s.wallHigh), s.captureRecoverAt)
	if finitePolicy(run.policy) {
		s.policy = run.policy
	}
	s.offSince = 0
	s.current.Store(run)
	s.notify()
	return run
}

// Record runs synchronously under the capture lock. The transaction contains
// only value fields and an immutable parsed DNS name.
func (r *Run) Record(e dns.Event) {
	r.offer(message{run: r, event: e}, 0)
}

// Checkpoint queues the wall sample and the proof boundary supplied by capture.
func (r *Run) Checkpoint(sample dns.HistoryCheckpoint) {
	r.offer(message{
		run: r,
		checkpoint: &checkpoint{
			at:              sample.AtUsec,
			verifiedThrough: min(sample.AtUsec, sample.VerifiedThroughUsec),
			stats: captureCounters{
				socketDrops:        sample.Stats.SocketDrops,
				pendingSkips:       sample.Stats.PendingSkips,
				reassemblyDiscards: sample.Stats.ReassemblyDiscards,
			},
		},
	}, sample.SocketStatsThroughUsec)
}

func (r *Run) offer(m message, socketStatsThrough int64) {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.Load() != r {
		return
	}
	// All producers hold gate. The worker can only make more space.
	room := len(s.queue) < cap(s.queue)
	if p := m.checkpoint; p != nil {
		if p.at < r.wallHigh {
			r.noteClockOverlap(p.at)
		} else if p.verifiedThrough < r.last.verifiedThrough {
			r.noteClockOverlap(p.verifiedThrough)
		} else if p.at <= r.queryHigh {
			r.confirmQueryRollback(p.at)
		}
		if r.last.stats != p.stats {
			through := p.at
			if r.last.stats.socketDrops != p.stats.socketDrops {
				through = max(through, socketStatsThrough)
			}
			recoverAt := afterQueryDeadline(through)
			// A replacement may need this horizon while the same run is active.
			s.captureRecoverAt = max(s.captureRecoverAt, recoverAt)
			r.noteGap(ReasonCaptureLossTail, recoverAt)
		}
		r.last = *p
		r.wallHigh = max(r.wallHigh, p.at)
		if !room {
			s.counts.missed++
			// A rejected sample may have been the only evidence of a clock
			// repeat or capture loss. Carry the guard to the next admitted one.
			r.noteGap(ReasonKnownLoss, p.at)
			return
		}
		p.revision, p.gap = r.revision, r.gap
		r.gap = captureGap{}
	} else {
		s.counts.offered++
		e := m.event
		at := e.TimestampUsec
		if at <= 0 {
			r.noteGap(ReasonKnownLoss, r.wallHigh)
		} else if at < r.last.verifiedThrough || (!e.TimedOut && at < max(r.last.at, r.lastReply)) {
			r.noteClockOverlap(at)
		} else if !e.TimedOut && at <= r.queryHigh {
			r.confirmQueryRollback(at)
		}
		if !e.TimedOut {
			r.lastReply = at
		}
		r.wallHigh = max(r.wallHigh, at)
		if !room {
			s.counts.full++
			if e.TimedOut && at > 0 && (r.gap.firstRejectedDeadline == 0 || at < r.gap.firstRejectedDeadline) {
				r.gap.firstRejectedDeadline = at
			}
			r.noteGap(ReasonKnownLoss, afterUsec(at))
			return
		}
	}
	s.admitted++
	m.admitted = s.admitted
	s.queue <- m
}

func (r *Run) highWater() int64 {
	return max(r.wallHigh, r.queryHigh)
}

// Replies and checkpoints sample the clock before taking the gate. A query
// can overtake either callback even within the same microsecond. Confirm
// the repeat under the gate before revoking proof.
// Timeout timestamps are deadlines, not observations of the current clock.
func (r *Run) confirmQueryRollback(at int64) {
	if now := r.store.now().UnixMicro(); now < r.queryHigh {
		r.noteClockOverlap(min(at, now))
	}
}

func (r *Run) noteClockOverlap(at int64) {
	r.revision++
	if r.gap.clockThrough == 0 || at < r.gap.clockFrom {
		r.gap.clockFrom = at
	}
	r.gap.clockThrough = max(r.gap.clockThrough, r.highWater())
}

func (r *Run) noteGap(reason string, recoverAt int64) {
	r.revision++
	r.gap.note(reason, recoverAt)
}

func (s *Store) retire(r *Run, end int64) {
	s.wallHigh = max(s.wallHigh, r.highWater(), end)
	s.offSince = end
	if end < s.wallHigh {
		s.offSince = afterUsec(s.wallHigh)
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
