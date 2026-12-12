// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	testHoldDown = 5 * time.Second
	testTick     = time.Second
)

var testStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// cluster simulates a group in synchronous rounds of one tick. In every round each live member sets its units,
// evaluates with what its peers published in the previous round, and publishes its own advertisement.
// A member that crashed or is paused is invisible to the others at once, as if failure detection were instant. A
// stalled member stays visible with its last advertisement but neither sets its units nor evaluates, like a member
// whose failure is not detected yet or whose decision loop is stuck.
//
// Every round also checks these invariants: the persisted epoch equals the advertised one; no evaluating member stays
// pending for twice the hold-down; a held member is in forced standby, advertises no units and keeps its epoch; and
// no member's decision makes a member it sees in forced standby a unit's owner or candidate.
type cluster struct {
	t     *testing.T
	now   time.Time
	nodes map[string]*node
	// cut[{observer, target}] hides target from observer.
	cut map[[2]string]bool
	// doubleActiveTicks counts rounds that ended with more than one visible member advertising StateActive.
	doubleActiveTicks int
}

type node struct {
	id      string
	core    *Core
	crashed bool
	paused  bool
	stalled bool
	// held is the operator's hold as the member's state file keeps it: a restart applies it again.
	held      bool
	units     []string
	persisted uint64
	adv       Member
	published bool
	last      Decision
	// pendingFrom is when the member last entered StatePending.
	pendingFrom time.Time
}

func newCluster(t *testing.T, epochs map[string]uint64, units map[string][]string) *cluster {
	t.Helper()
	c := &cluster{
		t:     t,
		now:   testStart,
		nodes: make(map[string]*node),
		cut:   make(map[[2]string]bool),
	}
	for id, epoch := range epochs {
		n := &node{
			id:          id,
			units:       units[id],
			persisted:   epoch,
			pendingFrom: c.now,
		}
		n.core = c.newCore(id, epoch)
		c.nodes[id] = n
	}
	return c
}

func (c *cluster) newCore(id string, epoch uint64) *Core {
	core, err := New(Config{
		Self:     id,
		HoldDown: testHoldDown,
	}, epoch, c.now)
	require.NoError(c.t, err)
	return core
}

func (c *cluster) ids() []string {
	return slices.Sorted(maps.Keys(c.nodes))
}

func (n *node) live() bool { return !n.crashed && !n.paused }

func (n *node) evaluates() bool { return n.live() && !n.stalled }

func (c *cluster) visible(observer, target string) bool {
	n := c.nodes[target]
	return n.live() && n.published && !c.cut[[2]string{observer, target}]
}

// tick runs one round.
func (c *cluster) tick() {
	c.now = c.now.Add(testTick)
	ids := c.ids()
	decisions := make(map[string]Decision, len(ids))
	views := make(map[string][]Member, len(ids))
	for _, id := range ids {
		n := c.nodes[id]
		if !n.evaluates() {
			continue
		}
		n.core.SetUnits(n.units)
		var view []Member
		for _, peer := range ids {
			if peer != id && c.visible(id, peer) {
				view = append(view, c.nodes[peer].adv)
			}
		}
		decisions[id] = n.core.Evaluate(c.now, view)
		views[id] = view
	}
	for id, d := range decisions {
		n := c.nodes[id]
		c.checkHold(n, d, views[id])
		if d.PersistEpoch {
			n.persisted = d.Self.Epoch
		}
		if n.persisted != d.Self.Epoch {
			c.t.Errorf("t=%s: %s advertises epoch %d but persisted %d", c.now.Sub(testStart), id, d.Self.Epoch,
				n.persisted)
		}
		if d.Self.State == StatePending {
			if n.last.Self.State != StatePending {
				n.pendingFrom = c.now
			}
			if c.now.Sub(n.pendingFrom) >= 2*testHoldDown {
				c.t.Errorf("t=%s: %s pending since %s", c.now.Sub(testStart), id, n.pendingFrom.Sub(testStart))
			}
		}
		n.adv, n.published, n.last = d.Self, true, d
	}
	// A stalled member counts too: it stays visible with its last advertisement.
	active := 0
	for _, n := range c.nodes {
		if n.live() && n.published && n.adv.State == StateActive {
			active++
		}
	}
	if active > 1 {
		c.doubleActiveTicks++
	}
}

// checkHold checks the forced standby invariants of one decision taken with view.
func (c *cluster) checkHold(n *node, d Decision, view []Member) {
	at := c.now.Sub(testStart)
	if held := d.Self.State == StateForcedStandby; held != n.held {
		c.t.Errorf("t=%s: %s is %s, held %v", at, n.id, d.Self.State, n.held)
	}
	if n.held && (len(d.Self.Units) > 0 || d.PersistEpoch) {
		c.t.Errorf("t=%s: held %s advertises units %v, epoch change %v", at, n.id, d.Self.Units, d.PersistEpoch)
	}
	held := map[string]bool{n.id: n.held}
	for _, m := range view {
		held[m.ID] = m.State == StateForcedStandby
	}
	for _, u := range d.Units {
		if held[u.Owner] || slices.ContainsFunc(u.Candidates, func(id string) bool { return held[id] }) {
			c.t.Errorf("t=%s: %s decided unit %+v with a member in forced standby", at, n.id, u)
		}
	}
}

func (c *cluster) run(d time.Duration) {
	for range int(d / testTick) {
		c.tick()
	}
}

func (c *cluster) crash(id string) {
	n := c.nodes[id]
	n.crashed, n.published, n.core = true, false, nil
}

func (c *cluster) restart(id string) {
	n := c.nodes[id]
	n.crashed, n.paused, n.stalled, n.published = false, false, false, false
	n.core = c.newCore(id, n.persisted)
	if n.held {
		n.core.Hold()
	}
	n.last, n.pendingFrom = Decision{}, c.now
}

func (c *cluster) setCut(a, b string, cut bool) {
	c.cut[[2]string{a, b}] = cut
	c.cut[[2]string{b, a}] = cut
}

// firstActive returns the first-ranked active member a decision sees, or empty when it sees none.
func firstActive(d Decision) string {
	if len(d.ActiveMembers) == 0 {
		return ""
	}
	return d.ActiveMembers[0]
}

// memberView is the part of a member's decision that the scenario tests compare.
type memberView struct {
	State  State
	Epoch  uint64
	Active string
	Split  bool
	Owned  []string
}

func (n *node) view() memberView {
	v := memberView{
		State:  n.last.Self.State,
		Epoch:  n.last.Self.Epoch,
		Active: firstActive(n.last),
		Split:  len(n.last.ActiveMembers) > 1,
	}
	for _, u := range n.last.Units {
		if n.last.Owns(u.ID) {
			v.Owned = append(v.Owned, u.ID)
		}
	}
	return v
}

// views returns the views of live members.
func (c *cluster) views() map[string]memberView {
	vs := make(map[string]memberView)
	for _, id := range c.ids() {
		if n := c.nodes[id]; n.live() {
			vs[id] = n.view()
		}
	}
	return vs
}

// Actions used by scenarios.

type action func(c *cluster)

func crash(id string) action   { return func(c *cluster) { c.crash(id) } }
func restart(id string) action { return func(c *cluster) { c.restart(id) } }
func pause(id string) action {
	return func(c *cluster) { c.nodes[id].paused = true; c.nodes[id].published = false }
}
func resume(id string) action  { return func(c *cluster) { c.nodes[id].paused = false } }
func stall(id string) action   { return func(c *cluster) { c.nodes[id].stalled = true } }
func unstall(id string) action { return func(c *cluster) { c.nodes[id].stalled = false } }

// promote, hold and release act as the operator's Functions do: the hold they save survives a restart.
func promote(id string) action {
	return func(c *cluster) { c.nodes[id].held = false; c.nodes[id].core.Promote() }
}
func hold(id string) action {
	return func(c *cluster) { c.nodes[id].held = true; c.nodes[id].core.Hold() }
}
func release(id string) action {
	return func(c *cluster) { c.nodes[id].held = false; c.nodes[id].core.Release() }
}
func cutLink(a, b string) action {
	return func(c *cluster) { c.setCut(a, b, true) }
}
func healLink(a, b string) action {
	return func(c *cluster) { c.setCut(a, b, false) }
}

// hide hides target from observer only.
func hide(observer, target string) action {
	return func(c *cluster) { c.cut[[2]string{observer, target}] = true }
}

func setUnits(id string, units ...string) action {
	return func(c *cluster) { c.nodes[id].units = units }
}

func actions(as ...action) action {
	return func(c *cluster) {
		for _, a := range as {
			a(c)
		}
	}
}

func (c *cluster) String() string {
	return fmt.Sprintf("t=%s %v", c.now.Sub(testStart), c.views())
}
