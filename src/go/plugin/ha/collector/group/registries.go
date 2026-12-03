// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// Listeners records which group holds which listener port in this process. Two groups never share a port, on any
// address: each group has its own listener, key and members. The process owns one Listeners for every group job.
type Listeners struct {
	mu     sync.Mutex
	byPort map[string]string // port -> group
}

func NewListeners() *Listeners {
	return &Listeners{
		byPort: make(map[string]string),
	}
}

// Holder returns the group other than group that holds the port of listen, or empty.
func (l *Listeners) Holder(listen, group string) string {
	port, err := listenPort(listen)
	if err != nil {
		return ""
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if holder := l.byPort[port]; holder != group {
		return holder
	}
	return ""
}

// Claim records that group holds the port of listen. It fails when another group holds it.
func (l *Listeners) Claim(listen, group string) error {
	port, err := listenPort(listen)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if holder, ok := l.byPort[port]; ok && holder != group {
		return fmt.Errorf("listen port is used by group %q", holder)
	}
	l.byPort[port] = group
	return nil
}

// Release removes the claim of group on the port of listen.
func (l *Listeners) Release(listen, group string) {
	port, err := listenPort(listen)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byPort[port] == group {
		delete(l.byPort, port)
	}
}

func listenPort(listen string) (string, error) {
	_, port, err := net.SplitHostPort(listen)
	return port, err
}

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
