// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

const (
	StateVerified = "verified"
	StateDisabled = "disabled"
	StateExpired  = "expired"
	StatePartial  = "partial"
	StateUnknown  = "unknown"

	ReasonVerified        = "capture_checkpoint_synced"
	ReasonDisabled        = "recording_off"
	ReasonExpired         = "retention_evicted"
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
	SyncedRows       uint64 `json:"synced_rows,omitempty"`
	PendingAfterUsec int64  `json:"pending_after_usec,omitempty"`
}

type Losses struct {
	SocketDrops        uint64 `json:"socket_drops,omitempty"`
	PendingSkips       uint64 `json:"pending_skips,omitempty"`
	ReassemblyDiscards uint64 `json:"reassembly_discards,omitempty"`
	QueueRejected      uint64 `json:"queue_rejected,omitempty"`
	RecorderRejected   uint64 `json:"recorder_rejected,omitempty"`
	UncertainWrites    uint64 `json:"uncertain_writes,omitempty"`
}

// captureLossHorizon describes terminal times affected by a question that
// may have been missed before its pending lifetime began.
type captureLossHorizon struct {
	AfterUsec  int64 `json:"after_usec"`
	BeforeUsec int64 `json:"before_usec"`
}

func (h *captureLossHorizon) merge(next captureLossHorizon) {
	if next.BeforeUsec <= next.AfterUsec {
		return
	}
	if h.BeforeUsec <= next.AfterUsec {
		*h = next
		return
	}
	h.AfterUsec = min(h.AfterUsec, next.AfterUsec)
	h.BeforeUsec = max(h.BeforeUsec, next.BeforeUsec)
}

func (l *Losses) addCapture(sample checkpoint, previous dns.Stats) captureLossHorizon {
	loss := Losses{
		SocketDrops:        sample.stats.SocketDrops - previous.SocketDrops,
		PendingSkips:       sample.stats.PendingSkips - previous.PendingSkips,
		ReassemblyDiscards: sample.stats.ReassemblyDiscards - previous.ReassemblyDiscards,
	}
	l.add(loss)
	return loss.missedStartHorizon(sample.at)
}

func (l Losses) missedStartHorizon(at int64) captureLossHorizon {
	// Capture can miss a query on the socket, reject it at pending capacity,
	// or discard its stream fragments before ever admitting it. Include the
	// exact terminal timeout deadline in this half-open interval.
	if l.SocketDrops == 0 && l.PendingSkips == 0 && l.ReassemblyDiscards == 0 {
		return captureLossHorizon{}
	}
	const width = dns.QueryTimeoutUsec + 1
	return captureLossHorizon{AfterUsec: at, BeforeUsec: min(at, math.MaxInt64-width) + width}
}

// Retained is the actual stream inventory, before applying query filters.
// Journal timestamps are the physical commit ordering. Observed bounds are
// supplied separately when every retained file's source ordering is known.
type Retained struct {
	Rows              uint64 `json:"rows"`
	Bytes             uint64 `json:"bytes"`
	FirstJournalUsec  int64  `json:"first_journal_usec,omitempty"`
	LastJournalUsec   int64  `json:"last_journal_usec,omitempty"`
	FirstObservedUsec int64  `json:"first_observed_usec,omitempty"`
	LastObservedUsec  int64  `json:"last_observed_usec,omitempty"`
}

func (w *worker) coverage(q coverageQuery) Coverage {
	if w.writer != nil {
		w.refresh()
		w.readObservedEdges()
	}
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
	offSince := w.offSince
	if r.StreamAbsent {
		offSince = math.MinInt64
	}

	for _, evidence := range w.state.OverlappingLosses {
		if evidence.AfterUsec < q.before && q.after < evidence.BeforeUsec {
			r.OverlappingLosses = append(r.OverlappingLosses, evidence)
		}
	}

	for _, bucket := range w.state.OlderLosses {
		if bucket.AfterUsec < q.before && q.after < bucket.BeforeUsec {
			r.OlderLossSummaries = append(r.OlderLossSummaries, bucket.LossSummary)
		}
	}

	preceding := q.after
	covered := func(after, before int64, state, reason string) {
		if after < before {
			i := Interval{AfterUsec: after, BeforeUsec: before, State: state, Reason: reason}
			r.Intervals = w.state.appendCoverage(r.Intervals, i, q.proof)
		}
	}
	uncertain := func(after, before int64) {
		if after >= before {
			return
		}
		switch {
		case w.storageFailed:
			covered(after, before, StateUnknown, ReasonStorage)
		case w.run == nil && active == nil && offSince != 0 && min(w.offCut, before) > offSince:
			covered(after, offSince, StateUnknown, ReasonNoCheckpoint)
			covered(max(after, offSince), min(w.offCut, before), StateDisabled, ReasonDisabled)
			covered(max(after, w.offCut), before, StateUnknown, ReasonNoCheckpoint)
		default:
			covered(after, before, StateUnknown, ReasonNoCheckpoint)
		}
	}

	if until := min(q.before, w.state.ExpiredBefore); until > preceding {
		// A physical deletion proves a coverage loss up to its physical
		// boundary. Only a verified observed edge (or an empty retained
		// stream) proves that none of the queried event times survive.
		expired := preceding
		if r.Retained != nil {
			switch {
			case r.Retained.Rows == 0:
				expired = until
			case r.Retained.FirstObservedUsec > 0:
				expired = min(until, r.Retained.FirstObservedUsec)
			}
		}
		if expired > preceding {
			covered(preceding, expired, StateExpired, ReasonExpired)
			preceding = expired
		}
		if until > preceding {
			covered(preceding, until, StatePartial, ReasonExpired)
			preceding = until
		}
	}
	for _, evidence := range w.state.Intervals {
		if preceding >= q.before {
			break
		}
		if evidence.BeforeUsec <= preceding || evidence.AfterUsec >= q.before {
			continue
		}
		if evidence.AfterUsec > preceding {
			uncertain(preceding, evidence.AfterUsec)
		}
		if evidence.State == StateVerified && (w.storageFailed || w.state.InventoryIncomplete) {
			evidence.State, evidence.Reason = StateUnknown, ReasonStorage
		}
		if (evidence.Losses != (Losses{}) || evidence.SyncedRows != 0) && evidence.LossBeforeUsec == 0 {
			evidence.LossAfterUsec, evidence.LossBeforeUsec = evidence.AfterUsec, evidence.BeforeUsec
		}
		evidence.AfterUsec = max(evidence.AfterUsec, preceding)
		evidence.BeforeUsec = min(evidence.BeforeUsec, q.before)
		preceding = evidence.BeforeUsec
		r.Intervals = w.state.appendCoverage(r.Intervals, evidence, q.proof)
	}
	uncertain(preceding, q.before)
	if len(r.Intervals) == 0 {
		return r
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
	return r
}

// Keep evidence on either side of the repeated wall times. Checkpoint
// counters describe their original interval and appear once in the result.
func (s *ledger) appendCoverage(intervals []Interval, i Interval, proof int64) []Interval {
	appendPart := func(before int64, state, reason string) {
		if before <= i.AfterUsec {
			return
		}
		part := i
		part.BeforeUsec, part.State, part.Reason = before, state, reason
		if state == StateVerified && before > proof {
			if i.AfterUsec < proof {
				part.BeforeUsec = proof
				intervals = append(intervals, part)
			}
			intervals = append(intervals, Interval{AfterUsec: max(i.AfterUsec, proof), BeforeUsec: before, State: StateUnknown, Reason: ReasonNoCheckpoint})
		} else {
			intervals = append(intervals, part)
		}
		i.AfterUsec = before
		i.Losses, i.SyncedRows, i.LossAfterUsec, i.LossBeforeUsec = Losses{}, 0, 0, 0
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

// addCheckpoint splits a verified interval at the carried-forward loss
// horizon. Its synced-row count still describes the original full interval.
func (s *ledger) addCheckpoint(i Interval) {
	after := max(i.AfterUsec, s.CaptureLoss.AfterUsec)
	before := min(i.BeforeUsec, s.CaptureLoss.BeforeUsec)
	if i.State != StateVerified || after >= before {
		s.add(i)
		return
	}
	if i.SyncedRows != 0 && i.LossBeforeUsec == 0 {
		i.LossAfterUsec, i.LossBeforeUsec = i.AfterUsec, i.BeforeUsec
	}
	if i.AfterUsec < after {
		prefix := i
		prefix.BeforeUsec = after
		s.add(prefix)
		i.SyncedRows, i.LossAfterUsec, i.LossBeforeUsec = 0, 0, 0
	}
	tail := i
	tail.AfterUsec, tail.BeforeUsec = after, before
	tail.State, tail.Reason = StatePartial, ReasonCaptureLossTail
	s.add(tail)
	i.AfterUsec = before
	i.SyncedRows, i.LossAfterUsec, i.LossBeforeUsec = 0, 0, 0
	s.add(i)
}

func (s *ledger) addOverlappingLoss(i Interval) {
	if len(s.OverlappingLosses) == maxIntervals {
		s.summarizeLoss(s.OverlappingLosses[0])
		s.OverlappingLosses = slices.Delete(s.OverlappingLosses, 0, 1)
	}
	s.OverlappingLosses = append(s.OverlappingLosses, i)
}

func (s *ledger) add(i Interval) {
	if i.AfterUsec >= i.BeforeUsec {
		return
	}
	n := len(s.Intervals)
	if n > 0 {
		last := &s.Intervals[n-1]
		if i.AfterUsec < last.BeforeUsec {
			s.clockOverlap(i.AfterUsec, min(i.BeforeUsec, last.BeforeUsec))
			if i.Losses != (Losses{}) {
				// Keep the full checkpoint counters once before clipping.
				loss := i
				loss.SyncedRows, loss.PendingAfterUsec = 0, 0
				s.addOverlappingLoss(loss)
				i.Losses = Losses{}
			}
			if i.BeforeUsec <= last.BeforeUsec {
				return
			}
			if i.SyncedRows != 0 && i.LossBeforeUsec == 0 {
				i.LossAfterUsec, i.LossBeforeUsec = i.AfterUsec, i.BeforeUsec
			}
			i.AfterUsec = last.BeforeUsec
		}
		if i.AfterUsec == last.BeforeUsec && i.State == last.State && i.Reason == last.Reason &&
			i.Losses == (Losses{}) && last.Losses == (Losses{}) &&
			i.LossBeforeUsec == 0 && last.LossBeforeUsec == 0 &&
			i.PendingAfterUsec == 0 && last.PendingAfterUsec == 0 {
			last.BeforeUsec = i.BeforeUsec
			last.SyncedRows += i.SyncedRows
			return
		}
	}
	s.Intervals = append(s.Intervals, i)
	if len(s.Intervals) > maxIntervals {
		s.summarizeLoss(s.Intervals[0])
		copy(s.Intervals, s.Intervals[len(s.Intervals)-maxIntervals:])
		s.Intervals = s.Intervals[:maxIntervals]
	}
}

func (s *ledger) prune(ageBefore int64) {
	before := max(ageBefore, s.ExpiredBefore)
	drop := 0
	for drop < len(s.Intervals) && s.Intervals[drop].BeforeUsec <= before {
		drop++
	}
	s.Intervals = slices.Delete(s.Intervals, 0, drop)
	s.OverlappingLosses = slices.DeleteFunc(s.OverlappingLosses, func(i Interval) bool { return i.BeforeUsec <= before })
	// Physical journal deletion can precede a still-retained observation range.
	s.OlderLosses = slices.DeleteFunc(s.OlderLosses, func(i lossSummaryBucket) bool { return i.BeforeUsec <= ageBefore })
}

func (s *ledger) clockOverlap(after, before int64) bool {
	if after >= before {
		return false
	}
	oldAfter, oldBefore := s.ClockAfter, s.ClockBefore
	if s.ClockAfter == 0 || after < s.ClockAfter {
		s.ClockAfter = after
	}
	s.ClockBefore = max(s.ClockBefore, before)
	return s.ClockAfter != oldAfter || s.ClockBefore != oldBefore
}
