// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// collectorMetrics groups the values that one part of a reply reports together. charts.yaml selects a value by the
// name of its group and field, for example operations_insert.
type collectorMetrics struct {
	meter metrix.SnapshotMeter

	// serverStatus values that every server reports.
	operations         metrix.SnapshotMeasureSetCounter
	connections        gaugeSet
	connectionsCreated metrix.SnapshotCounter
	network            metrix.SnapshotMeasureSetCounter
	memory             gaugeSet
	memoryPageFaults   metrix.SnapshotCounter
	asserts            metrix.SnapshotMeasureSetCounter

	// serverStatus values that every mongod reports, and no mongos.
	documents        metrix.SnapshotMeasureSetCounter
	documentsScanned metrix.SnapshotCounter
	indexesScanned   metrix.SnapshotCounter

	// serverStatus sections that depend on the server version and role.
	latency              optionalGaugeSet
	networkSlowDNS       optionalGaugeSet
	networkSlowSSL       optionalGaugeSet
	cursorsOpen          optionalGaugeSet
	cursorsOpenNoTimeout optionalGaugeSet
	cursorsOpened        optionalGaugeSet
	cursorsTimedOut      optionalGaugeSet
	cursorLifespan       optionalGaugeSet
	transactions         optionalGaugeSet
	transactionCommits   [len(commitTypes)]optionalGaugeSet
	globalLock           optionalGaugeSet
	locks                [len(lockTypes)]optionalGaugeSet
	tcmalloc             optionalGaugeSet
	tcmallocCPUCache     optionalGaugeSet
	tickets              optionalGaugeSet
	wiredTiger           optionalGaugeSet

	database gaugeSet

	member gaugeSet
	peer   gaugeSet

	shardNodes       gaugeSet
	shardDatabases   gaugeSet
	shardCollections gaugeSet
	shard            gaugeSet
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
		meter: meter,

		operations: meter.MeasureSetCounter("operations",
			measureFields("insert", "query", "update", "delete", "getmore", "command")),
		connections: newGaugeSet(
			meter,
			"connections",
			"available",
			"current",
			"active",
			"threaded",
			"exhaust_is_master",
			"exhaust_hello",
			"awaiting_topology_changes",
		),
		connectionsCreated: meter.Counter("connections_created"),
		network:            meter.MeasureSetCounter("network", measureFields("bytes_in", "bytes_out", "requests")),
		memory:             newGaugeSet(meter, "memory", "resident", "virtual"),
		memoryPageFaults:   meter.Counter("memory_page_faults"),
		asserts: meter.MeasureSetCounter("asserts",
			measureFields("regular", "warning", "msg", "user", "tripwire", "rollovers")),

		documents: meter.MeasureSetCounter("documents",
			measureFields("inserted", "deleted", "returned", "updated")),
		documentsScanned: meter.Counter("documents_scanned"),
		indexesScanned:   meter.Counter("indexes_scanned"),

		latency: newOptionalGaugeSet(meter, "latency",
			"reads_ops", "writes_ops", "commands_ops", "reads_micros", "writes_micros", "commands_micros"),
		networkSlowDNS:       newOptionalGaugeSet(meter, "network_slow_dns", "value"),
		networkSlowSSL:       newOptionalGaugeSet(meter, "network_slow_ssl", "value"),
		cursorsOpen:          newOptionalGaugeSet(meter, "cursors_open", "value"),
		cursorsOpenNoTimeout: newOptionalGaugeSet(meter, "cursors_open_no_timeout", "value"),
		cursorsOpened:        newOptionalGaugeSet(meter, "cursors_opened", "value"),
		cursorsTimedOut:      newOptionalGaugeSet(meter, "cursors_timed_out", "value"),
		cursorLifespan: newOptionalGaugeSet(meter, "cursor_lifespan",
			"le_1s", "1s_5s", "5s_15s", "15s_30s", "30s_1m", "1m_10m", "ge_10m"),
		transactions: newOptionalGaugeSet(meter, "transactions",
			"active", "inactive", "open", "prepared",
			"total_started", "total_aborted", "total_committed", "total_prepared"),
		globalLock: newOptionalGaugeSet(meter, "global_lock",
			"active_readers", "active_writers", "queued_readers", "queued_writers"),
		tcmalloc: newOptionalGaugeSet(meter, "tcmalloc",
			"allocated", "central_cache", "transfer_cache", "thread_cache", "pageheap_free", "pageheap_unmapped"),
		tcmallocCPUCache: newOptionalGaugeSet(meter, "tcmalloc_cpu_cache", "value"),
		tickets: newOptionalGaugeSet(meter, "tickets",
			"read_available", "read_out", "write_available", "write_out"),
		wiredTiger: newOptionalGaugeSet(meter, "wiredtiger",
			"cache_used", "cache_dirty", "pages_read", "pages_written", "unmodified_evicted", "modified_evicted"),

		database: newGaugeSet(meter, "database",
			"collections", "indexes", "views", "documents", "data_size", "index_size", "storage_size"),

		member: newGaugeSet(meter, "member", memberFields()...),
		peer:   newGaugeSet(meter, "peer", "uptime", "heartbeat_latency", "ping_rtt"),

		shardNodes:       newGaugeSet(meter, "shard_nodes", "aware", "unaware"),
		shardDatabases:   newGaugeSet(meter, "shard_databases", "partitioned", "unpartitioned"),
		shardCollections: newGaugeSet(meter, "shard_collections", "partitioned"),
		shard:            newGaugeSet(meter, "shard", "chunks"),
	}

	for i, commit := range commitTypes {
		labeled := meter.WithLabelSet(meter.LabelSet(metrix.Label{
			Key:   "commit_type",
			Value: commit.label,
		}))
		m.transactionCommits[i] = newOptionalGaugeSet(labeled, "commit", "success", "fail", "duration_micros")
	}
	for i, lock := range lockTypes {
		labeled := meter.WithLabelSet(meter.LabelSet(metrix.Label{
			Key:   "lock_type",
			Value: lock.label,
		}))
		m.locks[i] = newOptionalGaugeSet(labeled, "lock", "shared", "exclusive", "intent_shared", "intent_exclusive")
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

// gaugeSet is a group of gauges that can have a gap: without a value its charts stay, which plain gauges and counters
// cannot do. It also holds totals for that reason, so their charts set the incremental algorithm in charts.yaml.
type gaugeSet struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint
}

func newGaugeSet(meter metrix.SnapshotMeter, name string, fields ...string) gaugeSet {
	gap := make([]metrix.SampleValue, len(fields))
	for i := range gap {
		gap[i] = math.NaN()
	}
	return gaugeSet{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, measureFields(fields...)),
		gap: metrix.MeasureSetPoint{
			Values: gap,
		},
	}
}

// observe publishes values, or a gap in every field when values is nil.
func (g *gaugeSet) observe(values map[string]metrix.SampleValue, labels ...metrix.LabelSet) {
	if values == nil {
		g.ObservePoint(g.gap, labels...)
		return
	}
	g.ObserveFields(values, labels...)
}

// optionalGaugeSet is a gaugeSet for a section that some servers never report. It stays silent until the server
// reports the section for the first time, and has gaps when the section is missing after that.
type optionalGaugeSet struct {
	gaugeSet
	reported bool
}

func newOptionalGaugeSet(meter metrix.SnapshotMeter, name string, fields ...string) optionalGaugeSet {
	return optionalGaugeSet{
		gaugeSet: newGaugeSet(meter, name, fields...),
	}
}

// note remembers that the server reports the section, which it does when at least one value is not a gap.
func (g *optionalGaugeSet) note(values map[string]metrix.SampleValue) {
	for _, value := range values {
		if !math.IsNaN(value) {
			g.reported = true
			return
		}
	}
}

func (g *optionalGaugeSet) observe(values map[string]metrix.SampleValue) {
	g.note(values)
	if g.reported {
		g.gaugeSet.observe(values)
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}
