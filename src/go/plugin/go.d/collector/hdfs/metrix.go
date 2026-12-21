// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// metrics holds one instrument group per JMX bean kind.
type metrics struct {
	jvm              jvmMetrics
	rpcActivity      rpcActivityMetrics
	fsNamesystem     fsNamesystemMetrics
	fsDatasetState   fsDatasetStateMetrics
	dataNodeActivity dataNodeActivityMetrics
}

type jvmMetrics struct {
	heapCommitted       metrix.SnapshotGauge
	heapUsed            metrix.SnapshotGauge
	heapMax             metrix.SnapshotGauge
	gcCount             metrix.SnapshotCounter
	gcTime              metrix.SnapshotCounter
	gcInfo              metrix.SnapshotCounter
	gcWarn              metrix.SnapshotCounter
	threadsNew          metrix.SnapshotGauge
	threadsRunnable     metrix.SnapshotGauge
	threadsBlocked      metrix.SnapshotGauge
	threadsWaiting      metrix.SnapshotGauge
	threadsTimedWaiting metrix.SnapshotGauge
	threadsTerminated   metrix.SnapshotGauge
	logInfo             metrix.SnapshotCounter
	logError            metrix.SnapshotCounter
	logWarn             metrix.SnapshotCounter
	logFatal            metrix.SnapshotCounter
}

type rpcActivityMetrics struct {
	received       metrix.SnapshotCounter
	sent           metrix.SnapshotCounter
	calls          metrix.SnapshotCounter
	openConns      metrix.SnapshotGauge
	queueLength    metrix.SnapshotGauge
	queueTime      metrix.SnapshotGauge
	processingTime metrix.SnapshotGauge
}

type fsNamesystemMetrics struct {
	capacity              capacityMetrics
	load                  metrix.SnapshotGauge
	volumeFailures        metrix.SnapshotCounter
	files                 metrix.SnapshotGauge
	blocks                metrix.SnapshotGauge
	corruptBlocks         metrix.SnapshotGauge
	missingBlocks         metrix.SnapshotGauge
	underReplicatedBlocks metrix.SnapshotGauge
	liveNodes             metrix.SnapshotGauge
	deadNodes             metrix.SnapshotGauge
	staleNodes            metrix.SnapshotGauge
}

type fsDatasetStateMetrics struct {
	capacity      capacityMetrics
	failedVolumes metrix.SnapshotGauge
}

type dataNodeActivityMetrics struct {
	bytesRead    metrix.SnapshotCounter
	bytesWritten metrix.SnapshotCounter
}

// capacityMetrics is the capacity breakdown that the NameNode reports for the cluster and a DataNode for itself.
type capacityMetrics struct {
	total     metrix.SnapshotGauge
	remaining metrix.SnapshotGauge
	used      metrix.SnapshotGauge
	dfs       metrix.SnapshotGauge
	nonDFS    metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	m := store.Write().SnapshotMeter("")
	return metrics{
		jvm: jvmMetrics{
			heapCommitted:       m.Gauge("jvm_mem_heap_committed"),
			heapUsed:            m.Gauge("jvm_mem_heap_used"),
			heapMax:             m.Gauge("jvm_mem_heap_max"),
			gcCount:             m.Counter("jvm_gc_count"),
			gcTime:              m.Counter("jvm_gc_time_millis"),
			gcInfo:              m.Counter("jvm_gc_num_info_threshold_exceeded"),
			gcWarn:              m.Counter("jvm_gc_num_warn_threshold_exceeded"),
			threadsNew:          m.Gauge("jvm_threads_new"),
			threadsRunnable:     m.Gauge("jvm_threads_runnable"),
			threadsBlocked:      m.Gauge("jvm_threads_blocked"),
			threadsWaiting:      m.Gauge("jvm_threads_waiting"),
			threadsTimedWaiting: m.Gauge("jvm_threads_timed_waiting"),
			threadsTerminated:   m.Gauge("jvm_threads_terminated"),
			logInfo:             m.Counter("jvm_log_info"),
			logError:            m.Counter("jvm_log_error"),
			logWarn:             m.Counter("jvm_log_warn"),
			logFatal:            m.Counter("jvm_log_fatal"),
		},
		rpcActivity: rpcActivityMetrics{
			received:       m.Counter("rpc_received_bytes"),
			sent:           m.Counter("rpc_sent_bytes"),
			calls:          m.Counter("rpc_queue_time_num_ops"),
			openConns:      m.Gauge("rpc_num_open_connections"),
			queueLength:    m.Gauge("rpc_call_queue_length"),
			queueTime:      m.Gauge("rpc_queue_time_avg_time"),
			processingTime: m.Gauge("rpc_processing_time_avg_time"),
		},
		fsNamesystem: fsNamesystemMetrics{
			capacity:              newCapacityMetrics(m, "fsns_"),
			load:                  m.Gauge("fsns_total_load"),
			volumeFailures:        m.Counter("fsns_volume_failures_total"),
			files:                 m.Gauge("fsns_files_total"),
			blocks:                m.Gauge("fsns_blocks_total"),
			corruptBlocks:         m.Gauge("fsns_corrupt_blocks"),
			missingBlocks:         m.Gauge("fsns_missing_blocks"),
			underReplicatedBlocks: m.Gauge("fsns_under_replicated_blocks"),
			liveNodes:             m.Gauge("fsns_num_live_data_nodes"),
			deadNodes:             m.Gauge("fsns_num_dead_data_nodes"),
			staleNodes:            m.Gauge("fsns_stale_data_nodes"),
		},
		fsDatasetState: fsDatasetStateMetrics{
			capacity:      newCapacityMetrics(m, "fsds_"),
			failedVolumes: m.Gauge("fsds_num_failed_volumes"),
		},
		dataNodeActivity: dataNodeActivityMetrics{
			bytesRead:    m.Counter("dna_bytes_read"),
			bytesWritten: m.Counter("dna_bytes_written"),
		},
	}
}

func newCapacityMetrics(m metrix.SnapshotMeter, prefix string) capacityMetrics {
	return capacityMetrics{
		total:     m.Gauge(prefix + "capacity_total"),
		remaining: m.Gauge(prefix + "capacity_remaining"),
		used:      m.Gauge(prefix + "capacity_used"),
		dfs:       m.Gauge(prefix + "capacity_used_dfs"),
		nonDFS:    m.Gauge(prefix + "capacity_used_non_dfs"),
	}
}
