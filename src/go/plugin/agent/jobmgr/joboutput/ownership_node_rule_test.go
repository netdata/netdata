// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newNodeRuleController returns a controller with an ownership gate whose
// vnode authority holds configs.
func newNodeRuleController(configs map[string]*vnodes.Config) *DynCfgJobController {
	lookup := func(name string) (jobruntime.VnodeSnapshot, bool) {
		config, ok := configs[name]
		if !ok {
			return jobruntime.VnodeSnapshot{}, false
		}
		return jobruntime.VnodeSnapshot{
			Vnode: config.Resolve(&vnodes.Metadata{}),
			HA:    config.HA.Copy(),
		}, true
	}
	return &DynCfgJobController{
		nodes: newNodeIndex(),
		factory: &Factory{
			config: FactoryConfig{
				Ownership: countingOwnershipGate{
					calls: &atomic.Int64{},
				},
				Vnode: lookup,
				VnodeOwnership: func(name string) (string, *ownershipunit.Option, bool) {
					config, ok := configs[name]
					if !ok {
						return "", nil, false
					}
					return config.IdentityGUID(), config.HA.Copy(), true
				},
			},
		},
	}
}

func snmpVnodeConfig(name, address string, ha *ownershipunit.Option) *vnodes.Config {
	return &vnodes.Config{
		VirtualNode: vnodes.VirtualNode{
			Name: name,
		},
		Mode: "snmp",
		ModeSNMP: &vnodes.SNMPConfig{
			Address: address,
		},
		HA: ha,
	}
}

func TestVnodeEditConflictUsesIdentityGUID(t *testing.T) {
	// An SNMP vnode without a guid writes the node derived from its address.
	const address = "192.0.2.10"
	node := uuid.NewSHA1(uuid.NameSpaceDNS, []byte(address)).String()
	dcjc := newNodeRuleController(map[string]*vnodes.Config{
		"db": snmpVnodeConfig("db", address, nil),
	})
	dcjc.holdNode("m_a", &nodeHolding{
		label: "m:a",
		node:  node,
		sharing: nodeSharing{
			shared: true,
			unit:   "manual:a",
		},
	})
	dcjc.holdNode("m_b", &nodeHolding{
		label: "m:b",
		vnode: "db",
	})

	err := dcjc.VnodeEditConflict(snmpVnodeConfig("db", address, &ownershipunit.Option{
		Name: "b",
	}))
	require.Error(t, err)
	message, ok := dyncfg.PublicMessage(err)
	require.True(t, ok)
	require.Contains(t, message, "'m:a'")
}

func TestVnodeCommittedRemovalReleasesNode(t *testing.T) {
	const node = "22222222-2222-2222-2222-222222222222"
	configs := map[string]*vnodes.Config{
		"db": {
			VirtualNode: vnodes.VirtualNode{
				Name: "db",
				GUID: node,
			},
		},
	}
	dcjc := newNodeRuleController(configs)
	dcjc.holdNode("m_a", &nodeHolding{
		label: "m:a",
		vnode: "db",
	})
	shared := &nodeHolding{
		label: "m:b",
		node:  node,
		sharing: nodeSharing{
			shared: true,
			unit:   "manual:b",
		},
	}
	require.Error(t, dcjc.checkNodeRule("m_b", shared))

	removed := configs["db"]
	delete(configs, "db")
	dcjc.VnodeCommitted("db", removed, nil)

	require.NoError(t, dcjc.checkNodeRule("m_b", shared))
}

func TestVnodeCommittedMovesEpochOnOwnershipChange(t *testing.T) {
	const guidA = "11111111-1111-1111-1111-111111111111"
	const guidB = "22222222-2222-2222-2222-222222222222"
	vnode := func(guid string, ha *ownershipunit.Option) *vnodes.Config {
		return &vnodes.Config{
			VirtualNode: vnodes.VirtualNode{
				Name:     "db",
				Hostname: "db",
				GUID:     guid,
			},
			HA: ha,
		}
	}
	shared := &ownershipunit.Option{Name: "db"}
	tests := map[string]struct {
		tracked       bool
		before, after *vnodes.Config
		moves         bool
	}{
		"metadata only, tracked":   {tracked: true, before: vnode(guidA, shared), after: vnode(guidA, shared)},
		"metadata only, untracked": {before: vnode(guidA, nil), after: vnode(guidA, nil)},
		"reshare, tracked":         {tracked: true, before: vnode(guidA, nil), after: vnode(guidA, shared), moves: true},
		"reshare, untracked":       {before: vnode(guidA, nil), after: vnode(guidA, shared), moves: true},
		"GUID edit, untracked":     {before: vnode(guidA, nil), after: vnode(guidB, nil), moves: true},
		"addition":                 {after: vnode(guidA, nil), moves: true},
		"removal, tracked":         {tracked: true, before: vnode(guidA, nil), moves: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			configs := map[string]*vnodes.Config{"db": tc.before}
			dcjc := newNodeRuleController(configs)
			if tc.tracked {
				dcjc.holdNode("m_a", &nodeHolding{
					label: "m:a",
					vnode: "db",
				})
			}
			before := dcjc.readOwnershipEpoch()
			dcjc.VnodeCommitted("db", tc.before, tc.after)
			assert.Equal(t, tc.moves, dcjc.verifyOwnership(&candidateDelta{resolution: ownershipResolution{epoch: before}}) != nil)
		})
	}
}

func TestNodeConflictWaitAnswersRestart(t *testing.T) {
	// RESTART passes its preflight, then a shared job claims the vnode's node
	// before the activation installs: the activation waits on the conflict,
	// and the restart is answered with it.
	fixture := restartContinuationNew(t, nil)
	ruled := newNodeRuleController(map[string]*vnodes.Config{
		"db": {VirtualNode: vnodes.VirtualNode{Name: "db", Hostname: "db", GUID: "11111111-1111-1111-1111-111111111111"}},
	})
	fixture.controller.factory.config.Ownership = ruled.factory.config.Ownership
	fixture.controller.factory.config.Vnode = ruled.factory.config.Vnode
	fixture.controller.factory.config.VnodeOwnership = ruled.factory.config.VnodeOwnership
	fixture.config.Set("vnode", "db")
	seedDynCfgJobGraphRecord(t, fixture.controller, fixture.graph, fixture.config, dyncfg.StatusFailed)
	fixture.start(t)

	fixture.controller.holdNode("other", &nodeHolding{
		label: "test:other",
		node:  "11111111-1111-1111-1111-111111111111",
		sharing: nodeSharing{
			shared: true,
			unit:   "manual:other",
		},
	})
	fixture.apply(t, "internal/jobs/accepted-activation", 2)
	require.Nil(t, fixture.current)
	record, exists := fixture.graph.Lookup(fixture.config.FullName())
	require.True(t, exists)
	require.Equal(t, dyncfg.StatusAccepted.String(), record.Status)
	outcome := fixture.outcome(t)
	require.NoError(t, outcome.err)
	require.Equal(t, messageResult(400, nodeConflictError("test:other").Error()), outcome.result)
}
