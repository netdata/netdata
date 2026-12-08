// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import "math"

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
	ReasonIncomplete      = "mixed_coverage"
	ReasonNoCheckpoint    = "no_durable_checkpoint"
	ReasonStorage         = "storage_unavailable"
	ReasonRecorderBusy    = "recorder_unresponsive"
	ReasonClockOverlap    = "capture_clock_overlap"
	ReasonUncertainWrites = "journal_durability_uncertain"
)

type Coverage struct {
	State              string        `json:"state"`
	Reason             string        `json:"reason"`
	Recording          bool          `json:"recording"`
	StreamAbsent       bool          `json:"stream_absent,omitempty"`
	Intervals          []Interval    `json:"intervals,omitempty"`
	OverlappingLosses  []Interval    `json:"overlapping_losses,omitempty"`
	OlderLossSummaries []LossSummary `json:"older_loss_summaries,omitempty"`
	Retained           *Retained     `json:"retained,omitempty"`
}

// Interval represents a half-open evidence window. Reported loss counters
// describe that whole checkpoint interval, even when it overlaps only part of
// the query. They are never apportioned to a filter or a time subrange.
type Interval struct {
	AfterUsec        int64  `json:"after_usec"`
	BeforeUsec       int64  `json:"before_usec"`
	State            string `json:"state"`
	Reason           string `json:"reason"`
	Losses           Losses `json:"losses,omitzero"`
	LossAfterUsec    int64  `json:"loss_after_usec,omitempty"`
	LossBeforeUsec   int64  `json:"loss_before_usec,omitempty"`
	PendingAfterUsec int64  `json:"pending_after_usec,omitempty"`
}

func (i *Interval) clearLosses() {
	i.Losses = Losses{}
	i.LossAfterUsec, i.LossBeforeUsec = 0, 0
}

type Losses struct {
	SocketDrops        uint64 `json:"socket_drops,omitempty"`
	PendingSkips       uint64 `json:"pending_skips,omitempty"`
	ReassemblyDiscards uint64 `json:"reassembly_discards,omitempty"`
	QueueRejected      uint64 `json:"queue_rejected,omitempty"`
	RecorderRejected   uint64 `json:"recorder_rejected,omitempty"`
	UncertainWrites    uint64 `json:"uncertain_writes,omitempty"`
}

// Retained is the actual stream inventory, before applying query filters.
// Journal timestamps are the physical commit ordering. Observed bounds are
// supplied separately when all files have source timestamps and the
// inventory's ordering is verified.
type Retained struct {
	Rows              uint64 `json:"rows"`
	Bytes             uint64 `json:"bytes"`
	FirstJournalUsec  int64  `json:"first_journal_usec,omitempty"`
	LastJournalUsec   int64  `json:"last_journal_usec,omitempty"`
	FirstObservedUsec int64  `json:"first_observed_usec,omitempty"`
	LastObservedUsec  int64  `json:"last_observed_usec,omitempty"`
}

func (w *worker) coverage(q coverageQuery) Coverage {
	w.refresh()
	active := w.store.current.Load()
	r := Coverage{
		State:        StateUnknown,
		Reason:       ReasonNoCheckpoint,
		Recording:    active.recording(),
		StreamAbsent: w.absent && w.generation == 0 && w.run == nil && active == nil && !w.storageFailed,
		Retained:     w.retained,
	}
	if q.before <= q.after {
		return r
	}
	var offSince int64
	if w.run == nil && active == nil {
		offSince = w.offSince
		if r.StreamAbsent {
			offSince = math.MinInt64
		}
	}
	w.state.projectCoverage(&r, q, offSince, w.offCut, w.storageFailed)
	return r
}

// projectCoverage constructs a response without changing the durable evidence.
func (s *ledger) projectCoverage(r *Coverage, q coverageQuery, offSince, offCut int64, storageFailed bool) {
	for _, evidence := range s.OverlappingLosses {
		if evidence.AfterUsec < q.before && q.after < evidence.BeforeUsec {
			r.OverlappingLosses = append(r.OverlappingLosses, evidence)
		}
	}

	for _, bucket := range s.OlderLosses {
		if bucket.AfterUsec < q.before && q.after < bucket.BeforeUsec {
			r.OlderLossSummaries = append(r.OlderLossSummaries, bucket.LossSummary)
		}
	}

	preceding := q.after
	covered := func(after, before int64, state, reason string) {
		if after < before {
			i := Interval{AfterUsec: after, BeforeUsec: before, State: state, Reason: reason}
			r.Intervals = s.appendCoverage(r.Intervals, i, q.proof)
		}
	}
	uncertain := func(after, before int64) {
		if after >= before {
			return
		}
		switch {
		case storageFailed:
			covered(after, before, StateUnknown, ReasonStorage)
		case offSince != 0 && min(offCut, before) > offSince:
			covered(after, offSince, StateUnknown, ReasonNoCheckpoint)
			covered(max(after, offSince), min(offCut, before), StateDisabled, ReasonDisabled)
			covered(max(after, offCut), before, StateUnknown, ReasonNoCheckpoint)
		default:
			covered(after, before, StateUnknown, ReasonNoCheckpoint)
		}
	}

	if until := min(q.before, s.ExpiredBefore); until > preceding {
		// An eviction proves a gap in history. A known earliest retained
		// observation or an empty stream proves that part has no retained rows.
		expired := preceding
		if r.Retained != nil {
			switch {
			case r.Retained.Rows == 0:
				expired = until
			case r.Retained.FirstObservedUsec > 0:
				expired = min(until, r.Retained.FirstObservedUsec)
			}
		}
		covered(preceding, expired, StateExpired, ReasonExpired)
		covered(max(preceding, expired), until, StatePartial, ReasonExpired)
		preceding = until
	}
	for _, evidence := range s.Intervals {
		if evidence.AfterUsec >= q.before {
			break
		}
		if evidence.BeforeUsec <= q.after {
			continue
		}
		if min(evidence.BeforeUsec, q.before) <= preceding {
			// Expiration already describes this entire intersection. Report its
			// original loss separately. A surviving suffix carries it below.
			if evidence.Losses != (Losses{}) {
				evidence.PendingAfterUsec = 0
				r.OverlappingLosses = append(r.OverlappingLosses, evidence)
			}
			continue
		}
		if evidence.AfterUsec > preceding {
			uncertain(preceding, evidence.AfterUsec)
		}
		if evidence.State == StateVerified && (storageFailed || s.InventoryIncomplete) {
			evidence.State, evidence.Reason = StateUnknown, ReasonStorage
		}
		if evidence.Losses != (Losses{}) && evidence.LossBeforeUsec == 0 {
			evidence.LossAfterUsec, evidence.LossBeforeUsec = evidence.AfterUsec, evidence.BeforeUsec
		}
		evidence.AfterUsec = max(evidence.AfterUsec, preceding)
		evidence.BeforeUsec = min(evidence.BeforeUsec, q.before)
		preceding = evidence.BeforeUsec
		r.Intervals = s.appendCoverage(r.Intervals, evidence, q.proof)
	}
	uncertain(preceding, q.before)
	if len(r.Intervals) == 0 {
		return
	}
	r.State, r.Reason = r.Intervals[0].State, r.Intervals[0].Reason
	for _, evidence := range r.Intervals[1:] {
		if evidence.State != r.State {
			r.State, r.Reason = StatePartial, ReasonIncomplete
			break
		}
		if evidence.Reason != r.Reason {
			r.Reason = ReasonIncomplete
		}
	}
}

// Keep evidence on either side of the repeated wall times. Checkpoint
// counters describe their original interval and appear once in the result.
func (s *ledger) appendCoverage(intervals []Interval, i Interval, proof int64) []Interval {
	appendPart := func(before int64, state, reason string) {
		if before <= i.AfterUsec {
			return
		}
		if state == StateVerified && i.AfterUsec < s.RetentionUncertainBefore {
			part := i
			part.BeforeUsec = min(before, s.RetentionUncertainBefore)
			part.State, part.Reason = StateUnknown, ReasonEvictionUnknown
			intervals = append(intervals, part)
			i.AfterUsec = part.BeforeUsec
			i.clearLosses()
			if before <= i.AfterUsec {
				return
			}
		}
		part := i
		part.BeforeUsec, part.State, part.Reason = before, state, reason
		if state == StateVerified && before > proof {
			if part.AfterUsec < proof {
				part.BeforeUsec = proof
				intervals = append(intervals, part)
			}
			part = Interval{AfterUsec: max(i.AfterUsec, proof), BeforeUsec: before, State: StateUnknown, Reason: ReasonNoCheckpoint}
		}
		intervals = append(intervals, part)
		i.AfterUsec = before
		i.clearLosses()
	}
	if i.PendingAfterUsec != 0 {
		// Project the pending suffix at query time so a query on either side
		// can report the same original checkpoint counters once.
		boundary := min(i.PendingAfterUsec, i.BeforeUsec)
		i.PendingAfterUsec = 0
		appendPart(boundary, i.State, i.Reason)
		appendPart(i.BeforeUsec, StateUnknown, ReasonNoCheckpoint)
		return intervals
	}
	if i.State == StateVerified || i.State == StateDisabled {
		after := max(i.AfterUsec, s.ClockAfter)
		before := min(i.BeforeUsec, s.ClockBefore)
		if after < before {
			appendPart(after, i.State, i.Reason)
			appendPart(before, StateUnknown, ReasonClockOverlap)
		}
	}
	appendPart(i.BeforeUsec, i.State, i.Reason)
	return intervals
}
