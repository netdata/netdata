// SPDX-License-Identifier: GPL-3.0-or-later

package group

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/decision"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/ownersvc"
	"github.com/netdata/netdata/go/plugins/plugin/ha/internal/peer"

	"github.com/stretchr/testify/assert"
)

// Units count as sharing a node only when their collectors may run: the local member's own units, held or not, and
// the units of alive peers that are not held. A held peer's node list may still be held after its hold, when an
// earlier list arrives after the empty one it advertised.
func TestSharedNodeUnits(t *testing.T) {
	node := peer.NodeID{1}
	local := ownersvc.Units{Units: []ownersvc.Unit{{ID: "x", Node: ownersvc.NodeID(node)}}}
	peerWith := func(state peer.MemberState, advertised decision.State) peer.Peer {
		return peer.Peer{
			ID:         "b",
			State:      state,
			Advertised: decision.Member{ID: "b", State: advertised},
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
			view:  peer.View{Peers: []peer.Peer{peerWith(peer.Alive, decision.StateStandby)}},
			want:  []string{"x", "y"},
		},
		"a held peer's units are not counted": {
			units: local,
			view:  peer.View{Peers: []peer.Peer{peerWith(peer.Alive, decision.StateForcedStandby)}},
		},
		"a failed peer's units are not counted": {
			units: local,
			view:  peer.View{Peers: []peer.Peer{peerWith(peer.Failed, decision.StateActive)}},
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
