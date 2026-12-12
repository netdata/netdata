// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
)

// MemberState is a member's membership as this member sees it.
type MemberState uint8

const (
	// Alive means the member answers.
	Alive MemberState = iota
	// Failed means the member stopped answering, or a configured peer matches no known member.
	Failed
	// Left means the member left the group.
	Left
)

func (s MemberState) String() string {
	switch s {
	case Alive:
		return "alive"
	case Failed:
		return "failed"
	case Left:
		return "left"
	default:
		return "unknown"
	}
}

// Peer is one other member as this member sees it.
type Peer struct {
	ID      string
	Name    string
	Address string
	State   MemberState
	// Advertised is what the member advertises: its decision.Member with the latest unit list this member holds
	// for it. Meaningful while the member is alive.
	Advertised decision.Member
	// Nodes maps a unit of Advertised.Units to the node its jobs report into, for the units whose node the member
	// knows; nil when it knows none.
	Nodes map[string]NodeID
	// UnitsCurrent reports whether the unit list held is the one its metadata announces.
	UnitsCurrent bool
	// Since is when the member entered its membership state or, while alive, its advertised state.
	Since time.Time
}

// View is the group as this member sees it.
type View struct {
	// Peers are the other members memberlist reported, sorted by ID.
	Peers []Peer
	// ConfiguredPeers are the configured peer entries, one per address, in configuration order.
	ConfiguredPeers []ConfiguredPeer
}

// ConfiguredPeer is a configured peer entry and the members at its addresses.
type ConfiguredPeer struct {
	// Entry is the entry as configured: its first spelling when several name one address.
	Entry string
	// LookedUp reports whether a lookup of the entry completed, successfully or not; until then it matches nothing.
	LookedUp bool
	// Self reports whether the entry names an address of this member.
	Self bool
	// Members are the IDs of the known members, in any state, at the entry's addresses, sorted.
	Members []string
}

// Unmatched returns the configured peer entries that match no known member and name no address of this member,
// sorted.
func (v View) Unmatched() []string {
	var entries []string
	for _, e := range v.ConfiguredPeers {
		if !e.Self && len(e.Members) == 0 {
			entries = append(entries, e.Entry)
		}
	}
	slices.Sort(entries)
	return entries
}

// View returns the group as this member sees it now.
func (m *Membership) View() View {
	m.mu.Lock()
	defer m.mu.Unlock()
	var v View
	known := make(map[string][]string) // address -> IDs of the members at it
	for _, r := range m.records {
		known[r.address] = append(known[r.address], r.id)
		p := Peer{
			ID:      r.id,
			Name:    r.meta.Name,
			Address: r.address,
			State:   r.state,
			Since:   r.since,
			Advertised: decision.Member{
				ID:    r.id,
				Role:  r.meta.Role,
				Epoch: r.meta.Epoch,
			},
		}
		if l, ok := m.unitLists[r.id]; ok {
			p.Advertised.Units = slices.Clone(l.units)
			p.Nodes = maps.Clone(l.nodes)
			p.UnitsCurrent = l.digest == r.meta.UnitDigest
		} else {
			p.UnitsCurrent = r.meta.UnitCount == 0
		}
		v.Peers = append(v.Peers, p)
	}
	slices.SortFunc(v.Peers, func(a, b Peer) int { return strings.Compare(a.ID, b.ID) })
	for _, entry := range m.cfg.Peers {
		addrs, lookedUp := m.resolved[entry]
		e := ConfiguredPeer{
			Entry:    entry,
			LookedUp: lookedUp,
		}
		for _, a := range addrs {
			e.Self = e.Self || m.self[a]
			e.Members = append(e.Members, known[a]...)
		}
		slices.Sort(e.Members)
		e.Members = slices.Compact(e.Members)
		v.ConfiguredPeers = append(v.ConfiguredPeers, e)
	}
	return v
}
