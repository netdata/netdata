// SPDX-License-Identifier: GPL-3.0-or-later

package workload

// Two complete snapshots and their withdrawals can arrive while a reader is
// scheduled out. Keep that window without duplicating complete directory scans.
const cgroupHistoryCapacity = 4

// Cursors count consumed publications. The retained slots share immutable
// snapshots across subscribers. latest also serves subscribers that join later.
type cgroupHistory struct {
	frames   [cgroupHistoryCapacity]*classification
	latest   *classification
	sequence uint64
}

func (h *cgroupHistory) publish(m classification) {
	if m.closed && h.latest == nil {
		return // This connection made no complete publication.
	}
	h.frames[h.sequence%cgroupHistoryCapacity] = &m
	h.sequence++
	if m.closed {
		h.latest = nil
	} else {
		h.latest = &m
	}
}

func (h *cgroupHistory) oldestCursor() uint64 {
	return h.sequence - min(h.sequence, cgroupHistoryCapacity)
}

// Called with the feed lock held after a subscriber advances or leaves.
func (f *sharedFeed) pruneCgroupHistory() {
	h := &f.cgroups
	through := h.sequence
	for _, cursor := range f.subscribers {
		through = min(through, cursor)
	}
	for cursor := h.oldestCursor(); cursor < through; cursor++ {
		h.frames[cursor%cgroupHistoryCapacity] = nil
	}
}

func (s *Subscription) applyCgroups(h cgroupHistory) {
	if s.cgroupsInitial != nil {
		s.runtime.setCgroups(s.ctx, s.cgroupsInitial)
		s.cgroupsInitial = nil
	}
	if s.cgroupsCursor == h.sequence {
		return
	}
	for s.cgroupsCursor < h.sequence && s.ctx.Err() == nil {
		s.runtime.setCgroups(s.ctx, h.frames[s.cgroupsCursor%cgroupHistoryCapacity])
		s.cgroupsCursor++
	}
	f := s.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribers[s] = s.cgroupsCursor
	f.pruneCgroupHistory()
}
