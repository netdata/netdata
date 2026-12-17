// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// collectorMetrics has the instruments of the values that charts use.
type collectorMetrics struct {
	meter metrix.SnapshotMeter

	// By the name in the system table.
	events       map[string]metrix.SnapshotCounter // system.events
	metrics      map[string]metrix.SnapshotGauge   // system.metrics
	asyncMetrics map[string]metrix.SnapshotGauge   // system.asynchronous_metrics

	longestQuery metrix.SnapshotGauge
	diskFree     metrix.SnapshotGauge
	diskUsed     metrix.SnapshotGauge

	// tables has the gauges of the tables in the last poll. A server can have thousands of tables, and new gauges
	// on every poll would take most of its allocations.
	tables map[tableID]tableGauges
}

type tableGauges struct {
	size  metrix.SnapshotGauge
	parts metrix.SnapshotGauge
	rows  metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	m := &collectorMetrics{
		meter: meter,

		events:       make(map[string]metrix.SnapshotCounter, len(eventNames)),
		metrics:      make(map[string]metrix.SnapshotGauge, len(metricNames)),
		asyncMetrics: make(map[string]metrix.SnapshotGauge, len(asyncMetricNames)),

		longestQuery: meter.Gauge("longest_running_query_time"),
		diskFree:     meter.Gauge("disk_free_space_bytes"),
		diskUsed:     meter.Gauge("disk_used_space_bytes"),
	}

	for _, name := range eventNames {
		metric := "events_" + name
		if _, ok := failedEvents[name]; ok {
			metric = "events_Successful" + name
		}
		m.events[name] = meter.Counter(metric)
	}
	for _, name := range metricNames {
		m.metrics[name] = meter.Gauge("metrics_" + name)
	}
	for _, name := range asyncMetricNames {
		m.asyncMetrics[name] = meter.Gauge("async_metrics_" + name)
	}

	return m
}

func (m *collectorMetrics) newTableGauges(id tableID) tableGauges {
	meter := m.meter.WithLabels(
		metrix.Label{
			Key:   "database",
			Value: id.database,
		},
		metrix.Label{
			Key:   "table",
			Value: id.name,
		},
	)
	return tableGauges{
		size:  meter.Gauge("table_size_bytes"),
		parts: meter.Gauge("table_parts"),
		rows:  meter.Gauge("table_rows"),
	}
}

// failedEvents pairs the events that count queries with the ones that count failed queries. The charts show the
// difference as successful queries. It is too low when ClickHouse rejects queries before it runs them, for example
// because of a syntax error or too many running queries: it counts those only as failed.
var failedEvents = map[string]string{
	"Query":       "FailedQuery",
	"SelectQuery": "FailedSelectQuery",
	"InsertQuery": "FailedInsertQuery",
}

// renamedEvents has the old names of events, for servers from before the rename.
var renamedEvents = map[string]string{
	"MergesTimeMilliseconds": "MergeTotalMilliseconds", // ClickHouse 24.8
}

var eventNames = []string{
	"SlowRead",
	"ReadBackoff",
	"Query",
	"FailedQuery",
	"QueryTimeMicroseconds",
	"SelectQuery",
	"FailedSelectQuery",
	"SelectQueryTimeMicroseconds",
	"InsertQuery",
	"FailedInsertQuery",
	"InsertQueryTimeMicroseconds",
	"QueryMemoryLimitExceeded",
	"InsertedRows",
	"InsertedBytes",
	"DelayedInserts",
	"DelayedInsertsMilliseconds",
	"RejectedInserts",
	"SelectedRows",
	"SelectedBytes",
	"SelectedParts",
	"SelectedRanges",
	"SelectedMarks",
	"Merge",
	"MergedRows",
	"MergedUncompressedBytes",
	"MergeTotalMilliseconds",
	"MergeTreeDataWriterRows",
	"MergeTreeDataWriterUncompressedBytes",
	"MergeTreeDataWriterCompressedBytes",
	"UncompressedCacheHits",
	"UncompressedCacheMisses",
	"MarkCacheHits",
	"MarkCacheMisses",
	"Seek",
	"FileOpen",
	"ReadBufferFromFileDescriptorReadBytes",
	"WriteBufferFromFileDescriptorWriteBytes",
	"ReadBufferFromFileDescriptorRead",
	"WriteBufferFromFileDescriptorWrite",
	"ReadBufferFromFileDescriptorReadFailed",
	"WriteBufferFromFileDescriptorWriteFailed",
	"DistributedConnectionTries",
	"DistributedConnectionFailTry",
	"DistributedConnectionFailAtAll",
	"DistributedRejectedInserts",
	"DistributedDelayedInserts",
	"DistributedDelayedInsertsMilliseconds",
	"DistributedSyncInsertionTimeoutExceeded",
	"DistributedAsyncInsertionFailures",
	"ReplicatedDataLoss",
	"ReplicatedPartFetches",
	"ReplicatedPartFailedFetches",
	"ReplicatedPartMerges",
	"ReplicatedPartFetchesOfMerged",
}

var metricNames = []string{
	"Query",
	"TCPConnection",
	"HTTPConnection",
	"MySQLConnection",
	"PostgreSQLConnection",
	"InterserverConnection",
	"MemoryTracking",
	"QueryPreempted",
	"ReplicatedFetch",
	"ReplicatedSend",
	"ReplicatedChecks",
	"ReadonlyReplica",
	"PartsTemporary",
	"PartsPreActive",
	"PartsActive",
	"PartsDeleting",
	"PartsDeleteOnDestroy",
	"PartsOutdated",
	"PartsWide",
	"PartsCompact",
	"DistributedSend",
	"DistributedFilesToInsert",
}

var asyncMetricNames = []string{
	"Uptime",
	"MaxPartCountForPartition",
	replicaDelayMetric,
}
