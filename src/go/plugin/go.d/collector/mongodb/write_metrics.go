// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(s snapshot) {
	m := &c.metrics

	m.writeServerStatus(s.status)
	m.writeDatabases(c.inventory.databases, s.databases)
	m.writeReplicaSet(c.inventory.members, s.replicaSet)
	if c.inventory.sharded {
		m.writeSharding(c.inventory.shards, s.sharding)
	}
}

func (m *collectorMetrics) writeDatabases(names []string, stats map[string]*documentDBStats) {
	for _, name := range names {
		m.database.observe(databaseValues(stats[name]), m.label("database", name))
	}
}

func databaseValues(stats *documentDBStats) map[string]float64 {
	if stats == nil {
		return nil
	}
	return map[string]float64{
		"collections":  float64(stats.Collections),
		"indexes":      float64(stats.Indexes),
		"views":        float64(stats.Views),
		"documents":    float64(stats.Objects),
		"data_size":    float64(stats.DataSize),
		"index_size":   float64(stats.IndexSize),
		"storage_size": float64(stats.StorageSize),
	}
}

// writeReplicaSet leaves gaps for every known member without a status, because even its state is unknown then.
func (m *collectorMetrics) writeReplicaSet(members map[string]bool, status *documentReplSetStatus) {
	if status == nil {
		for name, hasPeerCharts := range members {
			labels := m.label("repl_set_member", name)
			m.member.observe(nil, labels)
			if hasPeerCharts {
				m.peer.observe(nil, labels)
			}
		}
		return
	}

	for _, member := range status.Members {
		labels := m.label("repl_set_member", member.Name)
		m.member.observe(memberValues(member, status.Date), labels)
		if members[member.Name] {
			m.peer.observe(peerValues(member, status.Date), labels)
		}
	}
}

func memberValues(member documentReplSetMember, now time.Time) map[string]float64 {
	values := map[string]float64{
		"replication_lag": millisecondsSince(member.OptimeDate, now),
		"health_up":       boolValue(member.Health == 1),
		"health_down":     boolValue(member.Health == 0),
	}
	for _, state := range memberStates {
		values[state.name] = boolValue(member.State == state.code)
	}
	return values
}

// peerValues are what the replying member knows about another one. It has no heartbeat or ping of its own.
func peerValues(member documentReplSetMember, now time.Time) map[string]float64 {
	if member.Self != nil {
		return nil
	}
	heartbeatLatency := math.NaN()
	if received := member.LastHeartbeatRecv; received != nil && !received.IsZero() {
		heartbeatLatency = millisecondsSince(*received, now)
	}
	return map[string]float64{
		"uptime":            float64(member.Uptime),
		"heartbeat_latency": heartbeatLatency,
		"ping_rtt":          valueOrGap(member.PingMs),
	}
}

func (m *collectorMetrics) writeSharding(shards []string, s shardingSnapshot) {
	m.shardNodes.observe(shardNodeValues(s.nodes))
	m.shardDatabases.observe(shardedDatabaseValues(s.databases))
	m.shardCollections.observe(map[string]float64{"partitioned": valueOrGap(s.shardedCollections)})

	for _, shard := range shards {
		var values map[string]float64
		if chunks, ok := s.chunks[shard]; ok {
			values = map[string]float64{"chunks": float64(chunks)}
		}
		m.shard.observe(values, m.label("shard_id", shard))
	}
}

func shardNodeValues(nodes *shardNodes) map[string]float64 {
	if nodes == nil {
		return nil
	}
	return map[string]float64{
		"aware":   float64(nodes.aware),
		"unaware": float64(nodes.unaware),
	}
}

func shardedDatabaseValues(databases *shardedDatabases) map[string]float64 {
	if databases == nil {
		return nil
	}
	return map[string]float64{
		"partitioned":   float64(databases.partitioned),
		"unpartitioned": float64(databases.unpartitioned),
	}
}

func (m *collectorMetrics) label(key, value string) metrix.LabelSet {
	return m.meter.LabelSet(metrix.Label{
		Key:   key,
		Value: value,
	})
}

func valueOrGap(v *int64) float64 {
	if v == nil {
		return math.NaN()
	}
	return float64(*v)
}

func boolValue(v bool) float64 {
	if v {
		return 1
	}
	return 0
}

func millisecondsSince(t, now time.Time) float64 {
	return float64(now.Sub(t).Milliseconds())
}
