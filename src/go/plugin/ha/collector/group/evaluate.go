// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// evaluate updates an already running group's public snapshot.
func (r *groupRuntime) evaluate() error {
	snapshot, err := r.decide()
	if err != nil {
		return err
	}
	r.publication.Update(snapshot.Members, snapshot.Units)
	return nil
}

// decide makes one decision and acts on it, in the order the group's guarantees need: a new takeover epoch is
// durable before it is advertised, logged or answered, and the consumers get their answers before the status rows and
// the report show the decision.
func (r *groupRuntime) decide() (status.Group, error) {
	now := r.c.now()
	view, peers := r.observe()
	units := r.ownership.Units(now)
	r.core.SetUnits(units.IDs())
	d := r.core.Evaluate(now, peers)
	if err := r.persistEpoch(d); err != nil {
		return status.Group{}, err
	}
	r.advertise(d, units)
	r.trackRole(d, now)
	r.ownership.Publish(units.Version, answers(d, units))
	r.decision = d
	r.units = units
	return r.statusSnapshot(view, now), nil
}

// observe returns the group as this member sees it and the alive peers' advertisements; nothing for a group without
// a listener.
func (r *groupRuntime) observe() (peer.View, []decision.Member) {
	if r.membership == nil {
		return peer.View{}, nil
	}
	view := r.membership.View()
	var peers []decision.Member
	for _, p := range view.Peers {
		if p.State == peer.Alive {
			peers = append(peers, p.Advertised)
		}
	}
	return view, peers
}

// persistEpoch makes the decision's new takeover epoch durable. A failure ends the runtime: the epoch cannot be
// advertised before it is durable.
func (r *groupRuntime) persistEpoch(d decision.Decision) error {
	if !d.PersistEpoch {
		return nil
	}
	c := r.c
	// A takeover never happens in forced standby, and a promotion ends it: the new state holds no hold.
	next := persistedState{TakeoverEpoch: d.Self.Epoch}
	if next.TakeoverEpoch <= r.persisted.TakeoverEpoch {
		return fmt.Errorf("group state %s: takeover epoch is exhausted", statePath(c.deps.StateDir, c.Name))
	}
	if _, err := storeState(c.deps.StateDir, c.Name, r.persisted, next, c.syncDir); err != nil {
		return err
	}
	r.persisted = next
	return nil
}

// advertise tells the peers what the decision makes this member advertise. A failure is logged and the next
// evaluation advertises again.
func (r *groupRuntime) advertise(d decision.Decision, units ownersvc.Units) {
	if r.membership == nil {
		return
	}
	c := r.c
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

// trackRole records when the member took its role and logs every new role or term.
func (r *groupRuntime) trackRole(d decision.Decision, now time.Time) {
	// A takeover starts a new term even when the role it replaces, carried over from a stopped runtime, was active.
	if !r.roleSince.IsZero() && d.Self.Role == r.role && !d.PersistEpoch {
		return
	}
	c := r.c
	r.role = d.Self.Role
	r.roleSince = now
	// The member name is the Agent's host name; the role and the epoch are code values.
	c.Info(publicLine("group %s: member %s is %s with takeover epoch %d", c.Name, c.deps.Member.Name,
		d.Self.Role, d.Self.Epoch))
}

// statusSnapshot builds the Function rows and updates the report Collect reads.
func (r *groupRuntime) statusSnapshot(view peer.View, now time.Time) status.Group {
	shared := sharedNodeUnits(r.units, view)
	r.logSharedNodes(shared)
	r.rememberNames(view)
	r.c.setReport(r.buildReport(view, entryStates(view), shared, trackNoOwner(r.noOwnerSince, r.decision.Units, now)))
	return status.Group{
		Name:    r.c.Name,
		Members: r.memberRows(view),
		Units:   r.unitRows(view),
	}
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
// happens while no active member is visible or briefly while a peer's unit list has not arrived, they keep their
// current state: a member that starts claims nothing, and a restarted coordinator does not stop the units its
// consumers still collect.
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
		if u.Node == (peer.NodeID{}) {
			continue
		}
		if nodes == nil {
			nodes = make(map[string]peer.NodeID)
		}
		nodes[u.ID] = u.Node
	}
	return nodes
}
