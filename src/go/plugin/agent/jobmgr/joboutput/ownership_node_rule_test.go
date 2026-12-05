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

	delete(configs, "db")
	dcjc.VnodeCommitted("db", nil)

	require.NoError(t, dcjc.checkNodeRule("m_b", shared))
}
