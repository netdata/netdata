// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// report is what the running runtime reports to Collect.
type report struct {
	role          status.Role
	epoch         uint64
	members       map[status.Membership]int
	activeMembers int
	units         unitCounts
	// noOwnerSince holds, for every unit without an owner in the latest decision, since when it has had none.
	noOwnerSince []time.Time
	entries      []entryState
}

// entryState is the state of a configured peer entry as the local member sees it.
type entryState struct {
	entry      string
	membership status.Membership
}

// unitCounts sums up the units of the group as the local member sees them.
type unitCounts struct {
	ownedHere       int
	ownedElsewhere  int
	noOwner         int
	singleCandidate int
	sharedNode      int
}

// entryStates returns the state of every configured peer entry whose lookup completed, except an entry that names only
// this member: failed while it matches no known member, otherwise the least available state of the members it matches
// (failed, then left, then alive). An entry normally names one member, but it can name several, such as a host name
// of several addresses.
func entryStates(view peer.View) []entryState {
	byID := make(map[string]peer.Peer, len(view.Peers))
	for _, p := range view.Peers {
		byID[p.ID] = p
	}
	var states []entryState
	for _, e := range view.ConfiguredPeers {
		if !e.LookedUp || (e.Self && len(e.Members) == 0) {
			continue
		}
		ms := status.MembershipFailed
		if len(e.Members) > 0 {
			ms = status.MembershipAlive
			for _, id := range e.Members {
				if m := membership(byID[id].State); unavailability(m) > unavailability(ms) {
					ms = m
				}
			}
		}
		states = append(states, entryState{
			entry:      e.Entry,
			membership: ms,
		})
	}
	return states
}

// unavailability orders memberships from alive to failed.
func unavailability(ms status.Membership) int {
	switch ms {
	case status.MembershipAlive:
		return 0
	case status.MembershipLeft:
		return 1
	default:
		return 2
	}
}

func (r *groupRuntime) buildReport(view peer.View, entries []entryState, shared []string,
	noOwnerSince []time.Time) *report {
	members := map[status.Membership]int{
		status.MembershipAlive: 1,
	}
	for _, p := range view.Peers {
		members[membership(p.State)]++
	}
	members[status.MembershipFailed] += len(view.Unmatched())
	var units unitCounts
	for _, u := range r.decision.Units {
		switch u.Owner {
		case "":
			units.noOwner++
		case r.decision.Self.ID:
			units.ownedHere++
		default:
			units.ownedElsewhere++
		}
		if u.SingleCandidate() {
			units.singleCandidate++
		}
	}
	units.sharedNode = len(shared)
	return &report{
		role:          role(r.decision.Self.Role),
		epoch:         r.decision.Self.Epoch,
		members:       members,
		activeMembers: len(r.decision.ActiveMembers),
		units:         units,
		noOwnerSince:  noOwnerSince,
		entries:       entries,
	}
}

func (c *Collector) setReport(latest *report) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.latest = latest
}

func (c *Collector) latestReport() (report, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.latest == nil {
		return report{}, false
	}
	return *c.latest, true
}
