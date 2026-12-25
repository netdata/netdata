// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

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

func (m *collectorMetrics) writeSharding(s snapshot) {
	observe := metrix.SnapshotMeasureSetGauge.ObserveOptional
	if s.status.isMongos() {
		observe = metrix.SnapshotMeasureSetGauge.ObserveExpected
	}
	observe(m.shardNodes, shardNodeValues(s.sharding.nodes))
	observe(m.shardDatabases, shardedDatabaseValues(s.sharding.databases))
	observe(m.shardCollections, map[string]float64{"partitioned": valueOrGap(s.sharding.shardedCollections)})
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
