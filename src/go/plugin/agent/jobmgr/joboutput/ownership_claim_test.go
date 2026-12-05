// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/assert"
)

func TestNextClaimNode(t *testing.T) {
	config := confgroup.Config{
		"module":          "test",
		"name":            "job",
		"update_every":    1,
		"__source_type__": "user",
		"__source__":      "test",
		"__provider__":    "test",
	}
	uid := config.UID()
	unit := ownershipunit.Unit{
		ID:   "manual:unit-a",
		Node: "node-a",
	}
	declared := func(node string) *nodeHolding {
		return &nodeHolding{
			label: "test:job",
			node:  node,
			sharing: nodeSharing{
				shared: true,
				unit:   unit.ID,
			},
		}
	}
	vnode := func() *nodeHolding {
		return &nodeHolding{
			label: "test:job",
			vnode: "db",
		}
	}
	nodeA := declared("node-a")
	vnodeDB := vnode()
	held := &OwnershipClaim{
		Unit:     unit,
		Claimant: uid,
		node:     nodeA,
	}
	nodeOnly := &OwnershipClaim{
		Claimant: uid,
		node:     vnodeDB,
		nodeOnly: true,
	}
	built := func(shared bool, node *nodeHolding, ruled bool) ownershipResolution {
		return ownershipResolution{
			known:  true,
			shared: shared,
			unit:   unit,
			config: config,
			node:   node,
			ruled:  ruled,
		}
	}
	enabled := func(phase candidatePhase) *candidateRecord {
		return &candidateRecord{
			Binding:    &candidateBinding{Config: config},
			Enablement: candidateEnabled,
			Phase:      phase,
		}
	}
	passive := &candidateRecord{
		Binding:    &candidateBinding{Config: config},
		Enablement: candidatePassive,
	}

	tests := map[string]struct {
		prior      *OwnershipClaim
		after      *candidateRecord
		resolution ownershipResolution
		want       *OwnershipClaim
	}{
		"a build that passed the rule sets the node": {
			after:      enabled(candidateRunning),
			resolution: built(true, nodeA, true),
			want:       held,
		},
		"an unshared vnode job holds a node-only claim": {
			after:      enabled(candidateRunning),
			resolution: built(false, vnodeDB, true),
			want:       nodeOnly,
		},
		"a failure never sets the node": {
			after:      enabled(candidateRetryWait),
			resolution: built(true, nodeA, false),
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
			},
		},
		"a failure never makes a node-only claim": {
			after:      enabled(candidateRetryWait),
			resolution: built(false, vnodeDB, false),
		},
		"a failure that resolves the same node keeps it": {
			prior:      held,
			after:      enabled(candidateRetryWait),
			resolution: built(true, declared("node-a"), false),
			want:       held,
		},
		"a failure that resolves the same vnode keeps a node-only claim": {
			prior:      nodeOnly,
			after:      enabled(candidateRetryWait),
			resolution: built(false, vnode(), false),
			want:       nodeOnly,
		},
		"a failure that resolves another node clears it": {
			prior:      held,
			after:      enabled(candidateRetryWait),
			resolution: built(true, declared("node-b"), false),
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
			},
		},
		"a failure that resolves nothing keeps the node": {
			prior: held,
			after: enabled(candidateRetryWait),
			want:  held,
		},
		"a node-conflict wait drops the node and keeps the unit": {
			prior:      held,
			after:      enabled(candidateWaitingPhase),
			resolution: nodeRefusedResolution(),
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
			},
		},
		"a node-conflict wait ends a node-only claim": {
			prior:      nodeOnly,
			after:      enabled(candidateWaitingPhase),
			resolution: nodeRefusedResolution(),
		},
		"a dormant claim holds no node": {
			prior: held,
			after: passive,
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
				Dormant:  true,
			},
		},
		"a node-only claim ends where a unit claim turns dormant": {
			prior: nodeOnly,
			after: passive,
		},
		"a claim held again holds no node until a build passes the rule": {
			prior: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
				Dormant:  true,
			},
			after: enabled(candidatePreparing),
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got := nextClaim(test.prior, &candidateDelta{
				after:      test.after,
				resolution: test.resolution,
			})
			assert.Equal(t, test.want, got)
		})
	}
}
