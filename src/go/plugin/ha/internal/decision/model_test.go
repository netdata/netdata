// SPDX-License-Identifier: GPL-3.0-or-later

package decision

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

const (
	// modelSeedBase and modelSchedules fix the randomized schedules; a failing subtest names its seed.
	modelSeedBase  = 20261203
	modelSchedules = 200
	// modelSettle exceeds the longest path to one active member after everything heals (twice the hold-down plus a
	// round to step down) and the lease duration.
	modelSettle = 3*testHoldDown + testLeaseTTL + 5*testTick
	modelQuiet  = time.Minute
)

var modelUnits = []string{"u0", "u1", "u2", "u3", "u4", "u5"}

// TestModel drives groups of two to four members through random schedules of crashes, restarts, pauses, stalls
// (a member that stays visible but stops deciding), one-way and two-way link cuts, unit list changes and handovers.
// Every round checks the harness invariants (see cluster). Once every member runs and every link is up, the views
// converge and the test checks that exactly one member is active, every unit has exactly one owner that all members
// agree on, and that nothing moves while nothing changes. Then the first-ranked member that is not active crashes and
// restarts: the units it did not collect keep their owners, and the units it collected stay where they moved.
func TestModel(t *testing.T) {
	// lackedUnits counts converged units owned by a member other than the active one, so the sticky rule is
	// exercised and not only the active member's units.
	lackedUnits := 0
	for i := range modelSchedules {
		seed := uint64(modelSeedBase + i)
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			c, trace := runModelSchedule(t, seed)
			if err := checkConverged(c); err != nil {
				t.Fatalf("seed %d: not converged after the schedule: %v\nschedule:\n%s", seed, err, trace)
			}
			lackedUnits += countLackedUnits(c)

			want := c.views()
			for range int(modelQuiet / testTick) {
				c.tick()
				for _, n := range c.nodes {
					if n.last.PersistEpoch {
						t.Fatalf(
							"seed %d: %s changed its epoch while nothing changed\nschedule:\n%s",
							seed,
							n.id,
							trace,
						)
					}
				}
				if !assert.Equalf(t, want, c.views(), "seed %d: decisions moved while nothing changed", seed) {
					t.Fatalf("schedule:\n%s", trace)
				}
			}

			// The same seed gives the same decisions.
			if i%10 == 0 {
				again, _ := runModelSchedule(t, seed)
				for range int(modelQuiet / testTick) {
					again.tick()
				}
				for _, id := range c.ids() {
					assert.Equalf(
						t,
						c.nodes[id].last,
						again.nodes[id].last,
						"seed %d: %s decided differently",
						seed,
						id,
					)
				}
			}

			if err := checkNoFailback(c); err != nil {
				t.Fatalf("seed %d: %v\nschedule:\n%s", seed, err, trace)
			}
		})
	}
	assert.Positive(t, lackedUnits, "no schedule converged with a unit the active member lacks")
}

func runModelSchedule(t *testing.T, seed uint64) (*cluster, string) {
	rng := rand.New(rand.NewPCG(seed, seed))
	var trace strings.Builder

	members := 2 + rng.IntN(3)
	epochs := make(map[string]uint64, members)
	units := make(map[string][]string, members)
	for i := range members {
		id := fmt.Sprintf("m%d", i)
		epochs[id] = uint64(rng.IntN(4))
		units[id] = randomUnits(rng)
	}
	fmt.Fprintf(&trace, "start epochs=%v units=%v\n", epochs, units)

	c := newCluster(t, epochs, units)
	ids := c.ids()
	pick := func(match func(n *node) bool) (*node, bool) {
		var ns []*node
		for _, id := range ids {
			if n := c.nodes[id]; match(n) {
				ns = append(ns, n)
			}
		}
		if len(ns) == 0 {
			return nil, false
		}
		return ns[rng.IntN(len(ns))], true
	}
	pair := func() (string, string) {
		a := rng.IntN(len(ids))
		b := (a + 1 + rng.IntN(len(ids)-1)) % len(ids)
		return ids[a], ids[b]
	}

	for range 10 + rng.IntN(30) {
		event := "none"
		switch rng.IntN(11) {
		case 0:
			if n, ok := pick(func(n *node) bool { return !n.crashed }); ok {
				c.crash(n.id)
				event = "crash " + n.id
			}
		case 1:
			if n, ok := pick(func(n *node) bool { return n.crashed }); ok {
				c.restart(n.id)
				event = "restart " + n.id
			}
		case 2:
			if n, ok := pick(func(n *node) bool { return n.live() }); ok {
				pause(n.id)(c)
				event = "pause " + n.id
			}
		case 3:
			if n, ok := pick(func(n *node) bool { return n.paused && !n.crashed }); ok {
				resume(n.id)(c)
				event = "resume " + n.id
			}
		case 4:
			a, b := pair()
			c.setCut(a, b, true)
			event = "cut " + a + "-" + b
		case 5:
			a, b := pair()
			hide(a, b)(c)
			event = "hide " + b + " from " + a
		case 6:
			a, b := pair()
			c.setCut(a, b, false)
			event = "heal " + a + "-" + b
		case 7:
			if n, ok := pick(func(n *node) bool { return true }); ok {
				n.units = randomUnits(rng)
				event = fmt.Sprintf("units %s=%v", n.id, n.units)
			}
		case 8:
			if n, ok := pick(func(n *node) bool { return !n.crashed }); ok {
				n.core.Promote()
				event = "promote " + n.id
			}
		case 9:
			if n, ok := pick(func(n *node) bool { return n.evaluates() }); ok {
				stall(n.id)(c)
				event = "stall " + n.id
			}
		case 10:
			if n, ok := pick(func(n *node) bool { return n.stalled }); ok {
				unstall(n.id)(c)
				event = "unstall " + n.id
			}
		}
		d := time.Duration(rng.IntN(16)) * testTick
		c.run(d)
		fmt.Fprintf(&trace, "%s, run %s -> %s\n", event, d, c)
	}

	for _, id := range ids {
		n := c.nodes[id]
		if n.crashed {
			c.restart(id)
		}
		n.paused, n.stalled = false, false
	}
	clear(c.cut)
	c.run(modelSettle)
	fmt.Fprintf(&trace, "all up, run %s -> %s\n", modelSettle, c)
	return c, trace.String()
}

func randomUnits(rng *rand.Rand) []string {
	var units []string
	for _, u := range modelUnits {
		if rng.IntN(2) == 0 {
			units = append(units, u)
		}
	}
	return units
}

// checkConverged checks the converged decisions of a group where every member runs and sees every other member.
func checkConverged(c *cluster) error {
	var errs []error
	ids := c.ids()

	var actives []string
	for _, id := range ids {
		if c.nodes[id].last.Self.State == StateActive {
			actives = append(actives, id)
		}
	}
	if len(actives) != 1 {
		return fmt.Errorf("active members %v, want exactly one", actives)
	}
	active := actives[0]

	holders := make(map[string][]string)
	for _, id := range ids {
		n := c.nodes[id]
		if n.last.Active != active || n.last.Split() {
			errs = append(
				errs,
				fmt.Errorf("%s sees active %q (split %v), want %q", id, n.last.Active, n.last.Split(), active),
			)
		}
		for _, u := range n.units {
			holders[u] = append(holders[u], id)
		}
	}

	for _, u := range slices.Sorted(maps.Keys(holders)) {
		// All members agree with the first one; the owner is then checked against the unit rules.
		want, _ := c.nodes[ids[0]].last.Unit(u)
		for _, id := range ids {
			if got, _ := c.nodes[id].last.Unit(u); !assert.ObjectsAreEqual(want, got) {
				errs = append(errs, fmt.Errorf("%s decided %+v, %s decided %+v", id, got, ids[0], want))
			}
		}
		if !slices.Equal(want.Candidates, holders[u]) {
			errs = append(errs, fmt.Errorf("unit %s has candidates %v, want %v", u, want.Candidates, holders[u]))
		}
		switch {
		case !slices.Contains(holders[u], want.Owner):
			errs = append(errs, fmt.Errorf("unit %s is owned by %q, not a holder", u, want.Owner))
		case slices.Contains(holders[u], active) && want.Owner != active:
			errs = append(errs, fmt.Errorf("unit %s is owned by %q, but the active member %s has it", u, want.Owner,
				active))
		}

		// Exactly one member owns the unit by its own decision, and only that member advertises it as collected.
		var owners, collectors []string
		for _, id := range ids {
			d := c.nodes[id].last
			if d.Owns(u) {
				owners = append(owners, id)
			}
			for _, hu := range d.Self.Units {
				if hu.ID == u && hu.Collecting {
					collectors = append(collectors, id)
				}
			}
		}
		if len(owners) != 1 || !slices.Equal(owners, collectors) {
			errs = append(errs, fmt.Errorf("unit %s has owners %v and collectors %v, want one", u, owners, collectors))
		}
	}
	for _, id := range ids {
		if n := len(c.nodes[id].last.Units); n != len(holders) {
			errs = append(errs, fmt.Errorf("%s knows %d units, want %d", id, n, len(holders)))
		}
	}
	return errors.Join(errs...)
}

// countLackedUnits counts the units of a converged group that the active member does not own.
func countLackedUnits(c *cluster) int {
	n := 0
	for _, id := range c.ids() {
		d := c.nodes[id].last
		for _, u := range d.Units {
			if d.Owns(u.ID) && d.Self.State != StateActive {
				n++
			}
		}
	}
	return n
}

// checkNoFailback crashes the first-ranked member that is not active, lets the group settle, restarts it and lets
// the group settle again. The returning member takes nothing back: every unit that has an owner while it is down
// keeps that owner after it returns.
func checkNoFailback(c *cluster) error {
	var returning *node
	for _, id := range c.ids() {
		n := c.nodes[id]
		if n.last.Self.State == StateActive {
			continue
		}
		if returning == nil || compareRank(n.last.Self, returning.last.Self) < 0 {
			returning = n
		}
	}
	if returning == nil {
		return nil
	}

	c.crash(returning.id)
	c.run(modelSettle)
	owners := make(map[string]string)
	for _, id := range c.ids() {
		if n := c.nodes[id]; n.live() {
			for _, u := range n.last.Units {
				owners[u.ID] = u.Owner
			}
		}
	}

	c.restart(returning.id)
	c.run(modelSettle)
	if err := checkConverged(c); err != nil {
		return fmt.Errorf("not converged after %s returned: %w", returning.id, err)
	}
	var errs []error
	for _, u := range c.nodes[returning.id].last.Units {
		if prev, ok := owners[u.ID]; ok && prev != u.Owner {
			errs = append(errs, fmt.Errorf("unit %s moved from %s to %s when %s returned", u.ID, prev, u.Owner,
				returning.id))
		}
	}
	return errors.Join(errs...)
}
