// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// collectorMetrics groups the values that one part of a reply reports together. charts.yaml selects a value by the
// name of its group and field, for example operations_insert.
type collectorMetrics struct {
	// serverStatus values that every server reports.
	operations         metrix.SnapshotMeasureSetCounter
	connections        metrix.SnapshotMeasureSetGauge
	connectionsCreated metrix.SnapshotCounter
	network            metrix.SnapshotMeasureSetCounter
	memory             metrix.SnapshotMeasureSetGauge
	memoryPageFaults   metrix.SnapshotCounter
	asserts            metrix.SnapshotMeasureSetCounter

	// serverStatus values that every mongod reports, and no mongos.
	documents        metrix.SnapshotMeasureSetCounter
	documentsScanned metrix.SnapshotCounter
	indexesScanned   metrix.SnapshotCounter

	// serverStatus sections that depend on the server version and role.
	latency              metrix.SnapshotMeasureSetGauge
	networkSlowDNS       metrix.SnapshotMeasureSetGauge
	networkSlowSSL       metrix.SnapshotMeasureSetGauge
	cursorsOpen          metrix.SnapshotMeasureSetGauge
	cursorsOpenNoTimeout metrix.SnapshotMeasureSetGauge
	cursorsOpened        metrix.SnapshotMeasureSetGauge
	cursorsTimedOut      metrix.SnapshotMeasureSetGauge
	cursorLifespan       metrix.SnapshotMeasureSetGauge
	transactions         metrix.SnapshotMeasureSetGauge
	transactionCommits   [len(commitTypes)]metrix.SnapshotMeasureSetGauge
	globalLock           metrix.SnapshotMeasureSetGauge
	locks                [len(lockTypes)]metrix.SnapshotMeasureSetGauge
	tcmalloc             metrix.SnapshotMeasureSetGauge
	tcmallocCPUCache     metrix.SnapshotMeasureSetGauge
	tickets              metrix.SnapshotMeasureSetGauge
	wiredTiger           metrix.SnapshotMeasureSetGauge

	database *metrix.Rows[string]

	member *metrix.Rows[string]
	peer   *metrix.Rows[string]

	shardNodes       metrix.SnapshotMeasureSetGauge
	shardDatabases   metrix.SnapshotMeasureSetGauge
	shardCollections metrix.SnapshotMeasureSetGauge
	shard            *metrix.Rows[string]
}

// lockTypes are the charted locks by the value of their lock_type label.
var lockTypes = [...]struct {
	label string
	from  func(*documentLocks) *documentLockType
}{
	{"global", func(l *documentLocks) *documentLockType { return l.Global }},
	{"database", func(l *documentLocks) *documentLockType { return l.Database }},
	{"collection", func(l *documentLocks) *documentLockType { return l.Collection }},
	{"mutex", func(l *documentLocks) *documentLockType { return l.Mutex }},
	{"metadata", func(l *documentLocks) *documentLockType { return l.Metadata }},
	{"oplog", func(l *documentLocks) *documentLockType { return l.Oplog }},
}

// commitTypes are the transaction commit types by the value of their commit_type label.
var commitTypes = [...]struct {
	label string
	from  func(*documentCommitTypes) *documentCommitType
}{
	{"noShards", func(c *documentCommitTypes) *documentCommitType { return &c.NoShards }},
	{"singleShard", func(c *documentCommitTypes) *documentCommitType { return &c.SingleShard }},
	{"singleWriteShard", func(c *documentCommitTypes) *documentCommitType { return &c.SingleWriteShard }},
	{"readOnly", func(c *documentCommitTypes) *documentCommitType { return &c.ReadOnly }},
	{"twoPhaseCommit", func(c *documentCommitTypes) *documentCommitType { return &c.TwoPhaseCommit }},
	{"recoverWithToken", func(c *documentCommitTypes) *documentCommitType { return &c.RecoverWithToken }},
}

// memberStates are the replica set member states by their code.
// https://www.mongodb.com/docs/manual/reference/replica-states/#replica-set-member-states
var memberStates = [...]struct {
	code int
	name string
}{
	{0, "startup"},
	{1, "primary"},
	{2, "secondary"},
	{3, "recovering"},
	{5, "startup2"},
	{6, "unknown"},
	{7, "arbiter"},
	{8, "down"},
	{9, "rollback"},
	{10, "removed"},
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	m := collectorMetrics{
		operations: meter.MeasureSetCounter("operations",
			measureFields("insert", "query", "update", "delete", "getmore", "command")),
		connections: meter.MeasureSetGauge("connections", measureFields(
			"available",
			"current",
			"active",
			"threaded",
			"exhaust_is_master",
			"exhaust_hello",
			"awaiting_topology_changes",
		)),
		connectionsCreated: meter.Counter("connections_created"),
		network:            meter.MeasureSetCounter("network", measureFields("bytes_in", "bytes_out", "requests")),
		memory:             meter.MeasureSetGauge("memory", measureFields("resident", "virtual")),
		memoryPageFaults:   meter.Counter("memory_page_faults"),
		asserts: meter.MeasureSetCounter("asserts",
			measureFields("regular", "warning", "msg", "user", "tripwire", "rollovers")),

		documents: meter.MeasureSetCounter("documents",
			measureFields("inserted", "deleted", "returned", "updated")),
		documentsScanned: meter.Counter("documents_scanned"),
		indexesScanned:   meter.Counter("indexes_scanned"),

		latency: meter.MeasureSetGauge("latency", measureFields(
			"reads_ops", "writes_ops", "commands_ops", "reads_micros", "writes_micros", "commands_micros")),
		networkSlowDNS:       meter.MeasureSetGauge("network_slow_dns", measureFields("value")),
		networkSlowSSL:       meter.MeasureSetGauge("network_slow_ssl", measureFields("value")),
		cursorsOpen:          meter.MeasureSetGauge("cursors_open", measureFields("value")),
		cursorsOpenNoTimeout: meter.MeasureSetGauge("cursors_open_no_timeout", measureFields("value")),
		cursorsOpened:        meter.MeasureSetGauge("cursors_opened", measureFields("value")),
		cursorsTimedOut:      meter.MeasureSetGauge("cursors_timed_out", measureFields("value")),
		cursorLifespan: meter.MeasureSetGauge("cursor_lifespan", measureFields(
			"le_1s", "1s_5s", "5s_15s", "15s_30s", "30s_1m", "1m_10m", "ge_10m")),
		transactions: meter.MeasureSetGauge("transactions", measureFields(
			"active", "inactive", "open", "prepared",
			"total_started", "total_aborted", "total_committed", "total_prepared")),
		globalLock: meter.MeasureSetGauge("global_lock", measureFields(
			"active_readers", "active_writers", "queued_readers", "queued_writers")),
		tcmalloc: meter.MeasureSetGauge("tcmalloc", measureFields(
			"allocated", "central_cache", "transfer_cache", "thread_cache", "pageheap_free", "pageheap_unmapped")),
		tcmallocCPUCache: meter.MeasureSetGauge("tcmalloc_cpu_cache", measureFields("value")),
		tickets: meter.MeasureSetGauge("tickets", measureFields(
			"read_available", "read_out", "write_available", "write_out")),
		wiredTiger: meter.MeasureSetGauge("wiredtiger", measureFields(
			"cache_used", "cache_dirty", "pages_read", "pages_written", "unmodified_evicted", "modified_evicted")),

		database: metrix.NewRows[string](meter, "database",
			"collections", "indexes", "views", "documents", "data_size", "index_size", "storage_size"),

		member: metrix.NewRows[string](meter, "member", memberFields()...),
		peer:   metrix.NewRows[string](meter, "peer", "uptime", "heartbeat_latency", "ping_rtt"),

		shardNodes:       meter.MeasureSetGauge("shard_nodes", measureFields("aware", "unaware")),
		shardDatabases:   meter.MeasureSetGauge("shard_databases", measureFields("partitioned", "unpartitioned")),
		shardCollections: meter.MeasureSetGauge("shard_collections", measureFields("partitioned")),
		shard:            metrix.NewRows[string](meter, "shard", "chunks"),
	}

	for i, commit := range commitTypes {
		labeled := meter.WithLabelSet(meter.LabelSet(metrix.Label{
			Key:   "commit_type",
			Value: commit.label,
		}))
		m.transactionCommits[i] = labeled.MeasureSetGauge("commit", measureFields("success", "fail", "duration_micros"))
	}
	for i, lock := range lockTypes {
		labeled := meter.WithLabelSet(meter.LabelSet(metrix.Label{
			Key:   "lock_type",
			Value: lock.label,
		}))
		m.locks[i] = labeled.MeasureSetGauge("lock", measureFields("shared", "exclusive", "intent_shared", "intent_exclusive"))
	}

	return m
}

func memberFields() []string {
	fields := []string{"replication_lag", "health_up", "health_down"}
	for _, state := range memberStates {
		fields = append(fields, state.name)
	}
	return fields
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}
