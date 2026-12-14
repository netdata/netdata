// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"maps"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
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
	reshared := &nodeHolding{
		label: "test:job",
		vnode: "db",
		pin: vnodeOwnership{
			nodeSharing: nodeSharing{
				shared: true,
				unit:   unit.ID,
			},
			node: "node-a",
		},
	}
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
		stale      bool // the prior claim's vnode was reshared since its build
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
		"a stale claim that resolves nothing turns dormant": {
			prior: held,
			after: enabled(candidateRetryWait),
			stale: true,
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
				Dormant:  true,
			},
		},
		"a stale claim is kept while its build is in flight": {
			prior: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
				node:     nodeA,
			},
			after: func() *candidateRecord {
				r := enabled(candidatePreparing)
				r.Active = &candidateWork{Config: config}
				return r
			}(),
			stale: true,
			want:  held,
		},
		"a stale claim is kept while a resumed wait builds": {
			prior: held,
			after: func() *candidateRecord {
				r := enabled(candidateWaitingPhase)
				r.Active = &candidateWork{Token: candidateWorkToken{Run: 1, Attempt: 2}, Config: config}
				r.WaitToken = candidateWorkToken{Run: 1, Attempt: 1}
				return r
			}(),
			stale: true,
			want:  held,
		},
		"a stale claim of a parked wait turns dormant": {
			prior: held,
			after: func() *candidateRecord {
				r := enabled(candidateWaitingPhase)
				r.Active = &candidateWork{Token: candidateWorkToken{Run: 1, Attempt: 1}, Config: config}
				r.WaitToken = r.Active.Token
				return r
			}(),
			stale: true,
			want: &OwnershipClaim{
				Unit:     unit,
				Claimant: uid,
				Dormant:  true,
			},
		},
		"a stale claim is kept while a rebuild follows a release": {
			prior: held,
			after: enabled(candidateWaitingPhase),
			resolution: ownershipResolution{
				rebuilding: true,
			},
			stale: true,
			want:  held,
		},
		"a stale node-only claim that resolves nothing ends": {
			prior: nodeOnly,
			after: enabled(candidateWaitingPhase),
			stale: true,
		},
		"a failure that resolves the reshared vnode keeps it as the failure built it": {
			prior:      nodeOnly,
			after:      enabled(candidateRetryWait),
			resolution: built(false, reshared, false),
			stale:      true,
			want: &OwnershipClaim{
				Claimant: uid,
				node:     reshared,
				nodeOnly: true,
			},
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
			}, test.stale)
			assert.Equal(t, test.want, got)
		})
	}
}

// A claim is stale when the vnode it was resolved from changed how its jobs
// are shared: judged by the node it holds, or by its unit when it holds none.
func TestStaleClaim(t *testing.T) {
	const (
		guidA = "11111111-1111-4111-8111-111111111111"
		guidB = "22222222-2222-4222-8222-222222222222"
	)
	config := confgroup.Config{
		"module":          "test",
		"name":            "job",
		"vnode":           "db",
		"update_every":    1,
		"__source_type__": "user",
		"__source__":      "test",
		"__provider__":    "test",
	}
	built := vnodeOwnershipFrom("db", guidA, &ownershipunit.Option{Name: "old"})
	unit := ownershipunit.Unit{
		ID:    built.unit,
		Group: built.group,
		Node:  built.node,
	}
	vnodeConfig := func(guid, name string) *vnodes.Config {
		return &vnodes.Config{
			VirtualNode: vnodes.VirtualNode{
				Name: "db",
				GUID: guid,
			},
			HA: &ownershipunit.Option{Name: name},
		}
	}
	held := func(node *nodeHolding) *OwnershipClaim {
		return &OwnershipClaim{
			Unit:     unit,
			Claimant: config.UID(),
			node:     node,
		}
	}
	holding := &nodeHolding{
		label: "test:job",
		vnode: "db",
		pin:   built,
	}
	unvnoded := maps.Clone(config)
	delete(unvnoded, "vnode")

	tests := map[string]struct {
		prior     *OwnershipClaim
		claimant  confgroup.Config
		vnode     *vnodes.Config
		wantStale bool
		wantRead  bool // the check read the node index epoch
	}{
		"a held node shared as built": {
			prior:    held(holding),
			vnode:    vnodeConfig(guidA, "old"),
			wantRead: true,
		},
		"a held node whose vnode was reshared": {
			prior:     held(holding),
			vnode:     vnodeConfig(guidA, "new"),
			wantStale: true,
			wantRead:  true,
		},
		"a claim without a node shared as built": {
			prior:    held(nil),
			vnode:    vnodeConfig(guidA, "old"),
			wantRead: true,
		},
		"a claim without a node whose vnode was reshared": {
			prior:     held(nil),
			vnode:     vnodeConfig(guidA, "new"),
			wantStale: true,
			wantRead:  true,
		},
		"a claim without a node whose vnode moved to another node": {
			prior:     held(nil),
			vnode:     vnodeConfig(guidB, "old"),
			wantStale: true,
			wantRead:  true,
		},
		"a claim without a node whose claimant reports into no vnode": {
			prior:    held(nil),
			claimant: unvnoded,
			vnode:    vnodeConfig(guidA, "new"),
		},
		"no prior claim": {
			vnode: vnodeConfig(guidA, "new"),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dcjc := newNodeRuleController(map[string]*vnodes.Config{"db": test.vnode})
			claimant := config
			if test.claimant != nil {
				claimant = test.claimant
			}
			delta := &candidateDelta{
				after: &candidateRecord{
					Binding:    &candidateBinding{Config: claimant},
					Enablement: candidateEnabled,
					Phase:      candidateWaitingPhase,
				},
			}
			assert.Equal(t, test.wantStale, dcjc.staleClaim(delta, test.prior))
			assert.Equal(t, test.wantRead, delta.resolution.epoch.read)
		})
	}
}
