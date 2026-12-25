// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// observeSnapshot records optional server fields and the database, replica set and shard inventories.
func (c *Collector) observeSnapshot(s snapshot) error {
	m := &c.metrics
	m.writeOptionalStatus(s.status)

	for name, stats := range s.databases {
		m.database.Add(name, databaseValues(stats), metrix.Label{Key: "database", Value: name})
	}
	m.database.EndListing(s.databasesComplete)

	if rs := s.replicaSet; rs != nil {
		for _, entry := range rs.Members {
			name := entry.Name
			label := metrix.Label{Key: "repl_set_member", Value: name}
			m.member.Add(name, memberValues(entry, rs.Date), label)
			// Determine peer eligibility once when a member joins, even across elections.
			if m.peer.Known(name) || (!m.member.Known(name) && entry.Self == nil) {
				m.peer.Add(name, peerValues(entry, rs.Date), label)
			}
		}
	}
	m.member.EndListing(s.replicaSet != nil)
	m.peer.EndListing(s.replicaSet != nil)

	m.writeSharding(s)
	for id, n := range s.sharding.chunks {
		m.shard.Add(id, map[string]float64{"chunks": float64(n)}, metrix.Label{Key: "shard_id", Value: id})
	}
	m.shard.EndListing(s.sharding.chunksComplete)
	return nil
}
