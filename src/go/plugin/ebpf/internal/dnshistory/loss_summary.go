// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"cmp"
	"slices"
)

const (
	lossBucketsPerRetention = 8
	maxOlderLossSummaries   = 16
)

// LossSummary reports discarded checkpoint counters over their combined
// half-open observation-time range. It makes no claim about coverage or how
// those counters are distributed inside the range.
type LossSummary struct {
	AfterUsec  int64  `json:"after_usec"`
	BeforeUsec int64  `json:"before_usec"`
	Losses     Losses `json:"losses"`
}

type lossSummaryBucket struct {
	LossSummary
	WidthUsec int64 `json:"bucket_width_usec,omitempty"`
}

func (s *ledger) summarizeLoss(i Interval) {
	if i.Losses == (Losses{}) {
		return
	}
	after, before := i.AfterUsec, i.BeforeUsec
	if i.LossBeforeUsec > i.LossAfterUsec {
		after, before = i.LossAfterUsec, i.LossBeforeUsec
	}
	retention := s.Policy.MaxDuration
	if retention <= 0 {
		retention = DefaultMaxDuration
	}
	width := max(1, retention.Microseconds()/lossBucketsPerRetention)
	s.addOlderLoss(lossSummaryBucket{
		LossSummary: LossSummary{AfterUsec: after, BeforeUsec: before, Losses: i.Losses},
		WidthUsec:   width,
	})
}

func (s *ledger) addOlderLoss(next lossSummaryBucket) {
	for i := range s.OlderLosses {
		bucket := &s.OlderLosses[i]
		if next.WidthUsec > 0 && bucket.WidthUsec == next.WidthUsec &&
			(bucket.BeforeUsec-1)/bucket.WidthUsec == (next.BeforeUsec-1)/next.WidthUsec {
			bucket.LossSummary.merge(next.LossSummary)
			return
		}
	}
	s.OlderLosses = append(s.OlderLosses, next)
	if len(s.OlderLosses) > maxOlderLossSummaries {
		// With a stable policy, a retention window spans at most nine buckets.
		// A clock or retention change can leave more live buckets. Combine the
		// two oldest; a combined range is closed to further bucket additions.
		slices.SortFunc(s.OlderLosses, func(a, b lossSummaryBucket) int {
			return cmp.Compare(a.BeforeUsec, b.BeforeUsec)
		})
		s.OlderLosses[1].LossSummary.merge(s.OlderLosses[0].LossSummary)
		s.OlderLosses[1].WidthUsec = 0
		s.OlderLosses = slices.Delete(s.OlderLosses, 0, 1)
	}
}

func (s *LossSummary) merge(next LossSummary) {
	s.AfterUsec = min(s.AfterUsec, next.AfterUsec)
	s.BeforeUsec = max(s.BeforeUsec, next.BeforeUsec)
	s.Losses.add(next.Losses)
}

func (l *Losses) add(next Losses) {
	l.SocketDrops += next.SocketDrops
	l.PendingSkips += next.PendingSkips
	l.ReassemblyDiscards += next.ReassemblyDiscards
	l.QueueRejected += next.QueueRejected
	l.RecorderRejected += next.RecorderRejected
	l.UncertainWrites += next.UncertainWrites
}
