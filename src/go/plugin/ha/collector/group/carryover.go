// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// Handoffs carries the decision state of a group's stopped runtime to the next runtime of the same group, so a
// configuration change does not reset the member's role. The process owns one Handoffs for every group job; a
// process start finds it empty.
type Handoffs struct {
	mu      sync.Mutex
	byGroup map[string]handoff
}

type handoff struct {
	member   string
	snapshot decision.Snapshot
	// role and roleSince are the role the stopped runtime reported and when it took it, so a runtime that resumes
	// the role keeps reporting how long the member has held it.
	role      decision.State
	roleSince time.Time
}

func NewHandoffs() *Handoffs {
	return &Handoffs{
		byGroup: make(map[string]handoff),
	}
}

// Put leaves the state of member's stopped runtime of group, replacing any earlier one.
func (h *Handoffs) Put(group, member string, ho handoff) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ho.member = member
	h.byGroup[group] = ho
}

// Take removes and returns the state left for group by member. The caller decides whether it is still current.
func (h *Handoffs) Take(group, member string) (handoff, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ho, ok := h.byGroup[group]
	delete(h.byGroup, group)
	if !ok || ho.member != member {
		return handoff{}, false
	}
	return ho, true
}
