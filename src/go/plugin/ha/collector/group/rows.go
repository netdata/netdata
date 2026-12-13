// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/status"
)

// rememberNames records the name of the member each configured peer entry matches, for the status view to show
// while the entry matches no known member. An entry that matches several members keeps no name.
func (r *groupRuntime) rememberNames(view peer.View) {
	for _, e := range view.ConfiguredPeers {
		if len(e.Members) > 1 {
			delete(r.entryNames, e.Entry)
		}
		if len(e.Members) != 1 {
			continue
		}
		for _, p := range view.Peers {
			if p.ID == e.Members[0] && p.Name != "" {
				r.entryNames[e.Entry] = p.Name
			}
		}
	}
}

func (r *groupRuntime) memberRows(view peer.View) []status.MemberRow {
	c := r.c
	// The address peers use once the listener runs; before that, the configured one.
	var address string
	if r.membership != nil {
		address = r.membership.Address()
	}
	if address == "" {
		address = c.Advertise
	}
	if address == "" {
		address = c.Listen
	}
	rows := []status.MemberRow{{
		Identity:   c.deps.Member,
		Address:    address,
		Local:      true,
		Membership: status.MembershipAlive,
		Role:       role(r.decision.Self.Role),
		Epoch:      r.decision.Self.Epoch,
		Since:      r.roleSince,
		Status:     r.listenerStatus,
	}}
	for _, p := range view.Peers {
		row := status.MemberRow{
			Identity: status.Identity{
				ID:   p.ID,
				Name: p.Name,
			},
			Address:    p.Address,
			Membership: membership(p.State),
			Epoch:      p.Advertised.Epoch,
			Since:      p.Since,
		}
		if p.State == peer.Alive {
			row.Role = role(p.Advertised.Role)
		}
		rows = append(rows, row)
	}
	for _, entry := range view.Unmatched() {
		rows = append(rows, status.MemberRow{
			// The last known name only: an ID from the past may belong to another Agent now.
			Identity: status.Identity{
				Name: r.entryNames[entry],
			},
			Address:    entry,
			Membership: status.MembershipFailed,
		})
	}
	return rows
}

// unitRows returns one row per unit the local member or a visible peer has.
func (r *groupRuntime) unitRows(view peer.View) []status.UnitRow {
	if len(r.decision.Units) == 0 {
		return nil
	}
	names := map[string]string{r.c.deps.Member.ID: r.c.deps.Member.Name}
	for _, p := range view.Peers {
		names[p.ID] = p.Name
	}
	member := func(id string) status.Identity {
		if id == "" {
			return status.Identity{}
		}
		return status.Identity{ID: id, Name: names[id]}
	}
	// Both lists are sorted by ID, and every local unit is in the decision.
	local := r.units.Units
	rows := make([]status.UnitRow, 0, len(r.decision.Units))
	for _, u := range r.decision.Units {
		candidates := make([]status.Identity, 0, len(u.Candidates))
		for _, id := range u.Candidates {
			candidates = append(candidates, member(id))
		}
		row := status.UnitRow{
			ID:         u.ID,
			Owner:      member(u.Owner),
			Candidates: candidates,
		}
		for len(local) > 0 && local[0].ID < u.ID {
			local = local[1:]
		}
		if len(local) > 0 && local[0].ID == u.ID {
			row.Module, row.Job = local[0].Module, local[0].Job
		}
		rows = append(rows, row)
	}
	return rows
}

func role(r decision.Role) status.Role {
	switch r {
	case decision.RoleActive:
		return status.RoleActive
	case decision.RoleStandby:
		return status.RoleStandby
	case decision.RoleForcedStandby:
		return status.RoleForcedStandby
	default:
		return status.RolePending
	}
}

func membership(s peer.MemberState) status.Membership {
	switch s {
	case peer.Alive:
		return status.MembershipAlive
	case peer.Left:
		return status.MembershipLeft
	default:
		return status.MembershipFailed
	}
}
