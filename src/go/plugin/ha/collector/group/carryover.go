// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// carryOvers carries the decision state of a group's stopped runtime to the next runtime of the same group, so a
// configuration change does not reset the member's role. The process holds one for every group job; a process
// start finds it empty.
type carryOvers struct {
	mu      sync.Mutex
	byGroup map[string]carryOver
}

type carryOver struct {
	member   string
	snapshot decision.Snapshot
	// role and roleSince are the role the stopped runtime reported and when it took it, so a runtime that continues
	// the role keeps reporting how long the member has held it.
	role      decision.Role
	roleSince time.Time
}

func newCarryOvers() *carryOvers {
	return &carryOvers{
		byGroup: make(map[string]carryOver),
	}
}

// Put leaves the state of member's stopped runtime of group, replacing any earlier one.
func (c *carryOvers) Put(group, member string, co carryOver) {
	c.mu.Lock()
	defer c.mu.Unlock()
	co.member = member
	c.byGroup[group] = co
}

// Take removes and returns the state left for group by member. The caller decides whether it is still current.
func (c *carryOvers) Take(group, member string) (carryOver, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	co, ok := c.byGroup[group]
	delete(c.byGroup, group)
	if !ok || co.member != member {
		return carryOver{}, false
	}
	return co, true
}
