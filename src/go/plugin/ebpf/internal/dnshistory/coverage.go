// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import "github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"

const (
	StateVerified = "verified"
	StateDisabled = "disabled"
	StateExpired  = "expired"
	StatePartial  = "partial"
	StateUnknown  = "unknown"

	ReasonVerified        = "capture_checkpoint_synced"
	ReasonDisabled        = "recording_off"
	ReasonExpired         = "retention_evicted"
	ReasonEvictionUnknown = "retention_eviction_uncertain"
	ReasonKnownLoss       = "known_loss"
	ReasonCaptureLossTail = "capture_loss_pending_horizon"
	ReasonNoCheckpoint    = "no_durable_checkpoint"
	ReasonStorage         = "storage_unavailable"
	ReasonRecorderBusy    = "recorder_unresponsive"
	ReasonClockOverlap    = "capture_clock_overlap"
	ReasonUncertainWrites = "journal_durability_uncertain"
)

type Coverage struct {
	State        string                 `json:"state"`
	Reason       string                 `json:"reason"`
	Recording    bool                   `json:"recording"`
	StreamAbsent bool                   `json:"stream_absent,omitempty"`
	Retained     *eventjournal.Retained `json:"retained,omitempty"`
}

// Proof identifies a confirmed window published before a journal scan.
type Proof struct {
	generation, revision, epoch uint64
	after, before               int64
}

func (p Proof) covers(after, before int64) bool {
	return p.after <= after && before <= p.before && before > after
}

func (s *Store) proofLocked() Proof {
	run := s.current.Load()
	if !run.recording() || s.proof.generation != run.generation || s.proof.revision != run.revision {
		return Proof{}
	}
	return s.proof
}

func (q coverageQuery) includesDeadline(at int64) bool {
	return at > 0 && q.after <= at && at < q.before
}

func (w *worker) coverage(q coverageQuery) Coverage {
	w.refresh()
	s := w.store
	s.gate.Lock()
	defer s.gate.Unlock()
	now := s.now().UnixMicro()
	active := s.current.Load()
	r := Coverage{
		State:        StateUnknown,
		Reason:       ReasonNoCheckpoint,
		Recording:    active.recording(),
		StreamAbsent: w.absent && !w.storageFailed,
		Retained:     w.retained,
	}
	if q.before <= q.after || active != w.run {
		return r
	}
	if w.storageFailed {
		r.Reason = ReasonStorage
		return r
	}
	if active == nil {
		s.sampleOff(now)
		if s.offSince > 0 && q.after >= s.offSince && q.before <= now {
			r.State, r.Reason = StateDisabled, ReasonDisabled
		}
		return r
	}
	if now < active.wallHigh {
		// A query may see the corrected clock before capture's next sample.
		w.resetWindow(ReasonClockOverlap, now, afterUsec(active.wallHigh))
		s.proof = Proof{}
	}
	current := s.proofLocked()
	if current.covers(q.after, q.before) && (!q.checkProof ||
		q.proof.epoch == current.epoch && q.proof.generation == current.generation &&
			q.proof.covers(q.after, q.before)) {
		r.State, r.Reason = StateVerified, ReasonVerified
		return r
	}
	if current == (Proof{}) && active.revision != w.checkedRevision {
		if reason := active.gap.why(); reason != "" {
			r.Reason = reason
		}
		return r
	}
	if w.gapReason == ReasonClockOverlap && (q.includesDeadline(w.earliestRejected) || q.includesDeadline(w.lastRejected)) {
		r.State, r.Reason = StatePartial, ReasonKnownLoss
		return r
	}
	if q.before <= w.gapAfter || q.after >= w.safeAfter {
		return r
	}
	switch w.gapReason {
	case ReasonKnownLoss, ReasonCaptureLossTail:
		r.State = StatePartial
	case ReasonExpired:
		if q.after < w.gapAfter {
			return r
		}
		if q.before <= w.safeAfter && r.Retained != nil &&
			(r.Retained.Rows == 0 || (r.Retained.FirstObservedUsec > 0 && q.before <= r.Retained.FirstObservedUsec)) {
			r.State = StateExpired
		}
	}
	r.Reason = w.gapReason
	return r
}

// sampleOff remembers observed wall times so another traversal cannot extend
// a verified off period backwards. Store.gate must be held.
func (s *Store) sampleOff(now int64) {
	if now < s.wallHigh {
		s.offSince = max(s.offSince, afterUsec(s.wallHigh))
	}
	s.wallHigh = max(s.wallHigh, now)
}
