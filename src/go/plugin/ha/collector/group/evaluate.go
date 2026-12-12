// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
)

func (r *groupRuntime) evaluate() error {
	c := r.c
	now := c.now()
	var view peer.View
	var peers []decision.Member
	if r.membership != nil {
		view = r.membership.View()
		for _, p := range view.Peers {
			if p.State == peer.Alive {
				peers = append(peers, p.Advertised)
			}
		}
	}
	units := r.ownership.Units(now)
	r.core.SetUnits(units.IDs())
	d := r.core.Evaluate(now, peers)
	if d.PersistEpoch {
		// A takeover never happens in forced standby, and a promotion ends it: the new state holds no hold.
		next := persistedState{TakeoverEpoch: d.Self.Epoch}
		if next.TakeoverEpoch <= r.persisted.TakeoverEpoch {
			return fmt.Errorf("group state %s: takeover epoch is exhausted", statePath(c.deps.StateDir, c.Name))
		}
		if _, err := storeState(c.deps.StateDir, c.Name, r.persisted, next, c.syncDir); err != nil {
			return err
		}
		r.persisted = next
	}
	if r.membership != nil {
		// A member in forced standby advertises no units, so no nodes either.
		var nodes map[string]peer.NodeID
		if d.Self.Role != decision.RoleForcedStandby {
			nodes = unitNodes(units)
		}
		if err := r.membership.Advertise(d.Self, nodes); err != nil {
			// The encoding errors hold fixed text and counts only, no configured value.
			c.Limit("ha-group-advertise:"+c.Name, 1, time.Minute).Warning(
				publicLine("group %s: advertise: %v", c.Name, err))
		}
	}
	// A takeover starts a new term even when the role it replaces, carried over from a stopped runtime, was active.
	if r.roleSince.IsZero() || d.Self.Role != r.role || d.PersistEpoch {
		r.role = d.Self.Role
		r.roleSince = now
		// The member name is the Agent's host name; the role and the epoch are code values.
		c.Info(publicLine("group %s: member %s is %s with takeover epoch %d", c.Name, c.deps.Member.Name,
			d.Self.Role, d.Self.Epoch))
	}
	r.ownership.Publish(units.Version, answers(d, units))
	r.decision = d
	r.units = units
	shared := sharedNodeUnits(units, view)
	r.logSharedNodes(shared)
	r.rememberNames(view)
	r.publication.Update(r.rows(view), r.unitRows(view))
	c.setReport(r.buildReport(view, entryStates(view), shared, trackNoOwner(r.noOwnerSince, d.Units, now)))
	return nil
}

// answers maps the decision to the answer every local consumer of a unit gets. In forced standby every local unit is
// answered STANDBY, a unit only this member has included.
func answers(d decision.Decision, units ownersvc.Units) map[string]ownership.Status {
	out := make(map[string]ownership.Status, len(units.Units))
	held := d.Self.Role == decision.RoleForcedStandby
	for _, lu := range units.Units {
		if held {
			out[lu.ID] = ownership.StatusStandby
			continue
		}
		if u, ok := d.Unit(lu.ID); ok {
			out[lu.ID] = answer(d.Self.ID, u.Owner)
		}
	}
	return out
}

// answer is what the local consumers of a unit are told for its owner. Without an owner, which on a member not held
// happens only while no active member is visible, they keep their current state: a member that starts claims nothing, and a restarted
// coordinator does not stop the units its consumers still collect.
func answer(self, owner string) ownership.Status {
	switch owner {
	case self:
		return ownership.StatusOwned
	case "":
		return ownership.StatusPending
	default:
		return ownership.StatusStandby
	}
}

// unitNodes returns the node of every local unit that reported one, for the peers.
func unitNodes(units ownersvc.Units) map[string]peer.NodeID {
	var nodes map[string]peer.NodeID
	for _, u := range units.Units {
		if u.Node == (ownersvc.NodeID{}) {
			continue
		}
		if nodes == nil {
			nodes = make(map[string]peer.NodeID)
		}
		nodes[u.ID] = peer.NodeID(u.Node)
	}
	return nodes
}
