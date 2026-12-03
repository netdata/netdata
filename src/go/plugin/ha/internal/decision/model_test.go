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
// agree on, and that nothing moves while nothing changes.
func TestModel(t *testing.T) {
	for i := range modelSchedules {
		seed := uint64(modelSeedBase + i)
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			c, trace := runModelSchedule(t, seed)
			if err := checkConverged(c); err != nil {
				t.Fatalf("seed %d: not converged after the schedule: %v\nschedule:\n%s", seed, err, trace)
			}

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
		})
	}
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
		want := Unit{
			ID:         u,
			Owner:      expectedOwner(c, active, holders[u]),
			Candidates: holders[u],
		}
		owners := 0
		for _, id := range ids {
			d := c.nodes[id].last
			if got, _ := d.Unit(u); !assert.ObjectsAreEqual(want, got) {
				errs = append(errs, fmt.Errorf("%s decided %+v, want %+v", id, got, want))
			}
			if d.Owns(u) {
				owners++
			}
		}
		if owners != 1 {
			errs = append(errs, fmt.Errorf("unit %s has %d owners", u, owners))
		}
	}
	for _, id := range ids {
		if n := len(c.nodes[id].last.Units); n != len(holders) {
			errs = append(errs, fmt.Errorf("%s knows %d units, want %d", id, n, len(holders)))
		}
	}
	return errors.Join(errs...)
}

// expectedOwner states the ownership policy independently of the implementation: the active member when it has
// the unit, otherwise the holder with the highest takeover epoch, then the lowest ID.
func expectedOwner(c *cluster, active string, holders []string) string {
	if slices.Contains(holders, active) {
		return active
	}
	best := holders[0]
	for _, id := range holders[1:] {
		be, ie := c.nodes[best].last.Self.Epoch, c.nodes[id].last.Self.Epoch
		if ie > be || (ie == be && id < best) {
			best = id
		}
	}
	return best
}
