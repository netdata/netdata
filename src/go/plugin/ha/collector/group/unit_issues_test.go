// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A unit counts as without an owner for longer than a normal election only once it has had no owner in every
// decision for longer than the bound; an owner, or the unit going away, starts its time again.
func TestNoOwnerOverdue(t *testing.T) {
	c := New(Dependencies{})
	holdDown := c.HoldDown.Duration()
	bound := c.noOwnerBound()
	require.Equal(t, 25*time.Second, bound, "twice the hold-down and the failure timeout at the defaults")

	activePeer := func(units ...string) decision.Member {
		m := decision.Member{
			ID:    "b",
			Role:  decision.RoleActive,
			Epoch: 1,
		}
		for _, u := range units {
			m.Units = append(m.Units, decision.AdvertisedUnit{
				ID:         u,
				Collecting: true,
			})
		}
		return m
	}
	// "0" ranks above this member "a" at an equal epoch.
	pendingPeer := decision.Member{
		ID:    "0",
		Role:  decision.RolePending,
		Units: []decision.AdvertisedUnit{{ID: "x"}},
	}
	type evaluation struct {
		units []string
		peers []decision.Member
	}
	type step struct {
		at   time.Duration
		eval *evaluation // nil: a collection only
		want int
	}
	tests := map[string]struct {
		held  bool
		steps []step
	}{
		"a member alone takes over within the hold-down": {
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x"}}},
				{at: holdDown, eval: &evaluation{units: []string{"x"}}},
				{at: bound + time.Second},
			},
		},
		"a member that defers to a higher-ranked pending peer takes over within twice the hold-down": {
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x"}, peers: []decision.Member{pendingPeer}}},
				{at: holdDown, eval: &evaluation{units: []string{"x"}, peers: []decision.Member{pendingPeer}}},
				{at: 2 * holdDown, eval: &evaluation{units: []string{"x"}, peers: []decision.Member{pendingPeer}}},
				{at: bound + time.Second},
			},
		},
		"a held member alone counts its unit after the bound": {
			held: true,
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x"}}},
				{at: bound},
				{at: bound + time.Second, want: 1},
			},
		},
		"a held member counts only the units no member outside forced standby has": {
			held: true,
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x", "y"}, peers: []decision.Member{activePeer("x")}}},
				{at: bound + time.Second, want: 1},
			},
		},
		"a held member counts the units of electing peers only until they elect": {
			held: true,
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x", "y"}, peers: []decision.Member{pendingPeer}}},
				{at: 2 * holdDown, eval: &evaluation{units: []string{"x", "y"}, peers: []decision.Member{activePeer("x")}}},
				{at: bound + time.Second, want: 1},
			},
		},
		"an owner starts the time again": {
			held: true,
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x"}, peers: []decision.Member{activePeer("x")}}},
				{at: 5 * time.Second, eval: &evaluation{units: []string{"x"}}},
				{at: 10 * time.Second, eval: &evaluation{units: []string{"x"}, peers: []decision.Member{activePeer("x")}}},
				{at: 15 * time.Second, eval: &evaluation{units: []string{"x"}}},
				{at: 5*time.Second + bound + time.Second},
				{at: 15*time.Second + bound + time.Second, want: 1},
			},
		},
		"a unit that goes away starts its time again": {
			held: true,
			steps: []step{
				{at: 0, eval: &evaluation{units: []string{"x"}}},
				{at: 10 * time.Second, eval: &evaluation{}},
				{at: 20 * time.Second, eval: &evaluation{units: []string{"x"}}},
				{at: bound + time.Second},
				{at: 20*time.Second + bound + time.Second, want: 1},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			start := time.Unix(1_000_000, 0)
			core, err := decision.New(decision.Config{
				Self:     "a",
				HoldDown: holdDown,
			}, 0, start)
			require.NoError(t, err)
			if tc.held {
				core.Hold()
			}
			since := make(map[string]time.Time)
			var noOwnerSince []time.Time
			for _, s := range tc.steps {
				now := start.Add(s.at)
				if s.eval != nil {
					core.SetUnits(s.eval.units)
					d := core.Evaluate(now, s.eval.peers)
					noOwnerSince = trackNoOwner(since, d.Units, now)
				}
				assert.Equal(t, s.want, overdueUnits(noOwnerSince, now, bound), "at %v", s.at)
			}
		})
	}
}

// Units count as sharing a node only when their collectors may run: the local member's own units, held or not, and
// the units of alive peers that are not held. A held peer's node list may still be held after its hold, when an
// earlier list arrives after the empty one it advertised.
func TestSharedNodeUnits(t *testing.T) {
	node := peer.NodeID{1}
	local := ownersvc.Units{Units: []ownersvc.Unit{{ID: "x", Node: ownersvc.NodeID(node)}}}
	peerWith := func(state peer.MemberState, advertised decision.Role) peer.Peer {
		return peer.Peer{
			ID:         "b",
			State:      state,
			Advertised: decision.Member{ID: "b", Role: advertised},
			Nodes:      map[string]peer.NodeID{"y": node},
		}
	}
	tests := map[string]struct {
		units ownersvc.Units
		view  peer.View
		want  []string
	}{
		"a local unit and a peer's unit on one node": {
			units: local,
			view:  peer.View{Peers: []peer.Peer{peerWith(peer.Alive, decision.RoleStandby)}},
			want:  []string{"x", "y"},
		},
		"a held peer's units are not counted": {
			units: local,
			view:  peer.View{Peers: []peer.Peer{peerWith(peer.Alive, decision.RoleForcedStandby)}},
		},
		"a failed peer's units are not counted": {
			units: local,
			view:  peer.View{Peers: []peer.Peer{peerWith(peer.Failed, decision.RoleActive)}},
		},
		"the local member's own units on one node": {
			units: ownersvc.Units{Units: []ownersvc.Unit{
				{ID: "x", Node: ownersvc.NodeID(node)},
				{ID: "z", Node: ownersvc.NodeID(node)},
			}},
			want: []string{"x", "z"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, sharedNodeUnits(tc.units, tc.view))
		})
	}
}
