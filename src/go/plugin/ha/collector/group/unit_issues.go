// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

// trackNoOwner updates since, from the units of a decision made at now, to since when each unit has had no owner:
// a unit keeps its time while it stays without an owner and loses it once it has an owner or is gone. It returns
// the times, a new slice the caller may keep.
func trackNoOwner(since map[string]time.Time, units []decision.Unit, now time.Time) []time.Time {
	seen := make(map[string]bool, len(since))
	for _, u := range units {
		if u.Owner != "" {
			continue
		}
		seen[u.ID] = true
		if _, ok := since[u.ID]; !ok {
			since[u.ID] = now
		}
	}
	maps.DeleteFunc(since, func(id string, _ time.Time) bool { return !seen[id] })
	return slices.Collect(maps.Values(since))
}

// noOwnerBound is the longest a normal election leaves a unit without an owner in this member's decisions. A member
// that is not held and sees no active member takes over by its own timer within twice the hold-down of losing sight
// of one, and from then on every unit it or a visible peer has gets an owner, except a unit only held members have;
// a unit it lacks waits at most one failure timeout more while a visible peer's unit list has not arrived.
// A held member waits for its peers instead: a peer may declare a failed active member failed later than this member
// does, by less than the failure timeout, then takes over by its own timer within twice the hold-down, and its
// takeover reaches this member with the write of its epoch and one exchange of advertisements. Twice the hold-down
// covers the peer's election; the failure timeout covers its later detection, the write and the exchange.
func (c *Collector) noOwnerBound() time.Duration {
	return 2*c.HoldDown.Duration() + c.FailureTimeout.Duration()
}

// overdueUnits counts the units that have had no owner for longer than bound at now.
func overdueUnits(noOwnerSince []time.Time, now time.Time, bound time.Duration) int {
	var n int
	for _, t := range noOwnerSince {
		if now.Sub(t) > bound {
			n++
		}
	}
	return n
}

// sharedNodeUnits returns, sorted, the units that report into a node another unit also reports into, as the local
// member and its alive peers that are not held know the units' nodes. Such units are most likely one target configured
// twice under different identities, so they are collected twice. A held peer collects nothing; its node list is skipped
// because an earlier list can arrive after the empty one it advertises.
func sharedNodeUnits(units ownersvc.Units, view peer.View) []string {
	byNode := make(map[peer.NodeID]map[string]bool)
	add := func(unit string, node peer.NodeID) {
		if byNode[node] == nil {
			byNode[node] = make(map[string]bool)
		}
		byNode[node][unit] = true
	}
	for _, u := range units.Units {
		if u.Node != (peer.NodeID{}) {
			add(u.ID, u.Node)
		}
	}
	for _, p := range view.Peers {
		if p.State != peer.Alive || p.Advertised.Role == decision.RoleForcedStandby {
			continue
		}
		for unit, node := range p.Nodes {
			add(unit, node)
		}
	}
	shared := make(map[string]bool)
	for _, set := range byNode {
		if len(set) > 1 {
			for unit := range set {
				shared[unit] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(shared))
}

// logSharedNodes warns once per change of the units that share a node.
func (r *groupRuntime) logSharedNodes(shared []string) {
	report := strings.Join(shared, ", ")
	if report == r.sharedLogged {
		return
	}
	r.sharedLogged = report
	if report != "" {
		r.c.Warningf("group %s: units report into a node another unit also reports into, so one target may be "+
			"configured under several identities: %s", r.c.Name, report)
	}
}
