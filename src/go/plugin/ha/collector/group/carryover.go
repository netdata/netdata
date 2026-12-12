// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// CarryOvers carries the decision state of a group's stopped runtime to the next runtime of the same group, so a
// configuration change does not reset the member's role. The process owns one CarryOvers for every group job; a
// process start finds it empty.
type CarryOvers struct {
	mu      sync.Mutex
	byGroup map[string]carryOver
}

type carryOver struct {
	member   string
	snapshot decision.Snapshot
	// role and roleSince are the role the stopped runtime reported and when it took it, so a runtime that resumes
	// the role keeps reporting how long the member has held it.
	role      decision.Role
	roleSince time.Time
}

func NewCarryOvers() *CarryOvers {
	return &CarryOvers{
		byGroup: make(map[string]carryOver),
	}
}

// Put leaves the state of member's stopped runtime of group, replacing any earlier one.
func (h *CarryOvers) Put(group, member string, ho carryOver) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ho.member = member
	h.byGroup[group] = ho
}

// Take removes and returns the state left for group by member. The caller decides whether it is still current.
func (h *CarryOvers) Take(group, member string) (carryOver, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ho, ok := h.byGroup[group]
	delete(h.byGroup, group)
	if !ok || ho.member != member {
		return carryOver{}, false
	}
	return ho, true
}
