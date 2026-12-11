// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

type VnodeLookup func(name string) (VnodeSnapshot, bool)

// VnodeSnapshot is an immutable view of one committed jobmgr vnode store entry.
//
// Revision changes on every stored vnode commit. MetadataRevision changes only
// when runtime-visible HOSTINFO/HOST_DEFINE metadata changes.
// Incarnation identifies the record's lifetime within its configuration owner;
// edits preserve it, while removal and re-creation allocate a new value.
// HA is the vnode's authored high availability option, nil when not set; it
// is not host metadata and does not change MetadataRevision.
type VnodeSnapshot struct {
	Vnode            *vnodes.VirtualNode
	HA               *ownershipunit.Option
	Incarnation      uint64
	Revision         uint64
	MetadataRevision uint64
}

func (s VnodeSnapshot) Copy() VnodeSnapshot {
	var vnode *vnodes.VirtualNode
	if s.Vnode != nil {
		vnode = s.Vnode.Copy()
	}
	return VnodeSnapshot{
		Vnode:            vnode,
		HA:               s.HA.Copy(),
		Incarnation:      s.Incarnation,
		Revision:         s.Revision,
		MetadataRevision: s.MetadataRevision,
	}
}

// Called during construction or synchronously by the owning job's collection loop.
// Configuration updates never write job state directly, so this copy has no competing writer.
func supplyConfiguredVnode(module any, vnode *vnodes.VirtualNode) {
	if consumer, ok := module.(collectorapi.ConfiguredVnodeConsumer); ok {
		snapshot := vnode.Copy()
		snapshot.Labels = snapshot.HostLabels()
		consumer.SetConfiguredVnode(*snapshot)
	}
}
