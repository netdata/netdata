// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type mongoMetrics struct {
	meter metrix.SnapshotMeter

	inserts, queries, updates, deletes, getMore, commands metrix.SnapshotCounter
	inserted, deleted, returned, updated                  metrix.SnapshotCounter
	scanned, scannedObjects                               metrix.SnapshotCounter
	connectionsAvailable, connectionsCurrent              metrix.SnapshotGauge
	connectionsCreated                                    metrix.SnapshotCounter
	connections                                           metricGroup
	bytesIn, bytesOut, requests                           metrix.SnapshotCounter
	resident, virtual                                     metrix.SnapshotGauge
	pageFaults                                            metrix.SnapshotCounter
	regular, warning, msg, user, tripwire, rollovers      metrix.SnapshotCounter

	latencies, globalLock, tcmalloc, wiredTiger                                                  optionalGroup
	slowDNS, slowSSL, cursorTotal, cursorNoTimeout, cursorOpened, cursorTimedOut, cursorLifespan optionalGroup
	transactions                                                                                 optionalGroup
	global, databaseLock, collection, mutex, metadata, oplog                                     optionalGroup
	noShards, singleShard, singleWriteShard, readOnly, twoPhaseCommit, recoverWithToken          optionalGroup

	database, member, peer, nodes, shardDatabases, shardCollections, shard metricGroup
}

// MeasureSet gauges can publish a gap for every field without losing the
// instance. This includes state flags (an unavailable member has no known
// state) and sparse totals, whose charts explicitly remain incremental.
type metricGroup struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint
}

func newGroup(meter metrix.SnapshotMeter, name string, fields ...string) metricGroup {
	specs := make([]metrix.MeasureFieldSpec, len(fields))
	gap := make([]float64, len(fields))
	for i, field := range fields {
		specs[i].Name = field
		gap[i] = math.NaN()
	}
	return metricGroup{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(specs...)),
		gap:                     metrix.MeasureSetPoint{Values: gap},
	}
}

// MongoDB exposes some serverStatus sections only after their first use.
// Remember presence from Check and later polls, but never replay old values.
type optionalGroup struct {
	metricGroup
	seen bool
}

func (g *optionalGroup) available(check, present bool) bool {
	g.seen = g.seen || present
	return !check && g.seen
}

func (g *optionalGroup) observe(check bool, fields map[string]float64) {
	if !g.available(check, fields != nil) {
		return
	}
	if fields == nil {
		g.ObservePoint(g.gap)
		return
	}
	g.ObserveFields(fields)
}

func newMetrics(store metrix.CollectorStore) mongoMetrics {
	meter := store.Write().SnapshotMeter("")
	optional := func(name string, fields ...string) optionalGroup {
		return optionalGroup{metricGroup: newGroup(meter, name, fields...)}
	}
	lock := func(kind string) optionalGroup {
		m := meter.WithLabelSet(meter.LabelSet(metrix.Label{Key: "lock_type", Value: kind}))
		return optionalGroup{
			metricGroup: newGroup(m, "lock", "shared", "exclusive", "intent_shared", "intent_exclusive"),
		}
	}
	commit := func(kind string) optionalGroup {
		m := meter.WithLabelSet(meter.LabelSet(metrix.Label{Key: "commit_type", Value: kind}))
		return optionalGroup{metricGroup: newGroup(m, "commit", "success", "fail", "duration_micros")}
	}
	memberFields := []string{"replication_lag", "health_up", "health_down"}
	for _, name := range memberStates {
		if name != "" {
			memberFields = append(memberFields, name)
		}
	}
	return mongoMetrics{
		meter:                meter,
		inserts:              meter.Counter("operations_insert"),
		queries:              meter.Counter("operations_query"),
		updates:              meter.Counter("operations_update"),
		deletes:              meter.Counter("operations_delete"),
		getMore:              meter.Counter("operations_getmore"),
		commands:             meter.Counter("operations_command"),
		inserted:             meter.Counter("documents_inserted"),
		deleted:              meter.Counter("documents_deleted"),
		returned:             meter.Counter("documents_returned"),
		updated:              meter.Counter("documents_updated"),
		scanned:              meter.Counter("indexes_scanned"),
		scannedObjects:       meter.Counter("documents_scanned"),
		connectionsAvailable: meter.Gauge("connections_available"),
		connectionsCurrent:   meter.Gauge("connections_current"),
		connectionsCreated:   meter.Counter("connections_created"),
		connections: newGroup(
			meter,
			"connections",
			"active",
			"threaded",
			"exhaust_is_master",
			"exhaust_hello",
			"awaiting_topology_changes",
		),
		bytesIn:    meter.Counter("network_bytes_in"),
		bytesOut:   meter.Counter("network_bytes_out"),
		requests:   meter.Counter("network_requests"),
		resident:   meter.Gauge("memory_resident"),
		virtual:    meter.Gauge("memory_virtual"),
		pageFaults: meter.Counter("memory_page_faults"),
		regular:    meter.Counter("asserts_regular"),
		warning:    meter.Counter("asserts_warning"),
		msg:        meter.Counter("asserts_msg"),
		user:       meter.Counter("asserts_user"),
		tripwire:   meter.Counter("asserts_tripwire"),
		rollovers:  meter.Counter("asserts_rollovers"),

		latencies: optional(
			"latency",
			"reads_ops",
			"writes_ops",
			"commands_ops",
			"reads_micros",
			"writes_micros",
			"commands_micros",
		),
		globalLock: optional(
			"global_lock",
			"active_readers",
			"active_writers",
			"queued_readers",
			"queued_writers",
		),
		tcmalloc: optional(
			"tcmalloc",
			"allocated",
			"central_cache",
			"transfer_cache",
			"thread_cache",
			"pageheap_free",
			"pageheap_unmapped",
		),
		wiredTiger: optional(
			"wiredtiger",
			"read_available",
			"read_out",
			"write_available",
			"write_out",
			"cache_used",
			"cache_dirty",
			"pages_read",
			"pages_written",
			"unmodified_evicted",
			"modified_evicted",
		),
		slowDNS:         optional("network_slow_dns", "operations"),
		slowSSL:         optional("network_slow_ssl", "operations"),
		cursorTotal:     optional("cursors_open", "total"),
		cursorNoTimeout: optional("cursors_open_no_timeout", "value"),
		cursorOpened:    optional("cursors_opened", "total"),
		cursorTimedOut:  optional("cursors_timed_out", "total"),
		cursorLifespan: optional(
			"cursor_lifespan",
			"le_1s",
			"1s_5s",
			"5s_15s",
			"15s_30s",
			"30s_1m",
			"1m_10m",
			"ge_10m",
		),
		transactions: optional(
			"txn",
			"active",
			"inactive",
			"open",
			"prepared",
			"total_started",
			"total_aborted",
			"total_committed",
			"total_prepared",
		),
		global:           lock("global"),
		databaseLock:     lock("database"),
		collection:       lock("collection"),
		mutex:            lock("mutex"),
		metadata:         lock("metadata"),
		oplog:            lock("oplog"),
		noShards:         commit("noShards"),
		singleShard:      commit("singleShard"),
		singleWriteShard: commit("singleWriteShard"),
		readOnly:         commit("readOnly"),
		twoPhaseCommit:   commit("twoPhaseCommit"),
		recoverWithToken: commit("recoverWithToken"),

		database: newGroup(
			meter,
			"database",
			"collections",
			"indexes",
			"views",
			"documents",
			"data_size",
			"index_size",
			"storage_size",
		),
		member:           newGroup(meter, "member", memberFields...),
		peer:             newGroup(meter, "peer", "uptime", "heartbeat_latency", "ping_rtt"),
		nodes:            newGroup(meter, "shard_nodes", "aware", "unaware"),
		shardDatabases:   newGroup(meter, "shard_databases", "partitioned", "unpartitioned"),
		shardCollections: newGroup(meter, "shard_collections", "partitioned", "unpartitioned"),
		shard:            newGroup(meter, "shard", "chunks"),
	}
}
