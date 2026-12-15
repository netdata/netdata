// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"maps"
	"slices"
)

// inventory remembers which entities exist, never their values. An entity keeps its charts, as gaps, while a command
// fails, and loses them when a complete read no longer lists it.
type inventory struct {
	databases []string
	// members maps each replica set member to whether it has peer charts: the uptime, heartbeat and ping that the
	// replying member measures for the others.
	members map[string]bool
	sharded bool
	shards  []string
}

func (inv *inventory) update(s snapshot) {
	if s.databasesComplete {
		inv.databases = slices.Sorted(maps.Keys(s.databases))
	}
	if s.replicaSet != nil {
		inv.updateMembers(s.replicaSet.Members)
	}
	if s.status.isMongos() {
		inv.sharded = true
	}
	if s.sharding.chunksComplete {
		inv.shards = slices.Sorted(maps.Keys(s.sharding.chunks))
	}
}

// updateMembers decides on a member's peer charts when it first appears and keeps the decision until it leaves the
// set. A connection that follows a new primary makes a former peer the replying member, which must not remove its charts.
func (inv *inventory) updateMembers(members []documentReplSetMember) {
	known := inv.members
	inv.members = make(map[string]bool, len(members))
	for _, member := range members {
		hasPeerCharts, ok := known[member.Name]
		if !ok {
			hasPeerCharts = member.Self == nil
		}
		inv.members[member.Name] = hasPeerCharts
	}
}
