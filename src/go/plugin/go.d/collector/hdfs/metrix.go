// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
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

	rpcReceived       metrix.SnapshotCounter
	rpcSent           metrix.SnapshotCounter
	rpcCalls          metrix.SnapshotCounter
	rpcOpen           metrix.SnapshotGauge
	rpcQueueLength    metrix.SnapshotGauge
	rpcQueueTime      metrix.SnapshotGauge
	rpcProcessingTime metrix.SnapshotGauge

	cluster               capacityMetrics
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

	dataset       capacityMetrics
	failedVolumes metrix.SnapshotGauge
	bytesRead     metrix.SnapshotCounter
	bytesWritten  metrix.SnapshotCounter
}

type capacityMetrics struct {
	total     metrix.SnapshotGauge
	remaining metrix.SnapshotGauge
	used      metrix.SnapshotGauge
	dfs       metrix.SnapshotGauge
	nonDFS    metrix.SnapshotGauge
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

func newMetrics(store metrix.CollectorStore) metrics {
	m := store.Write().SnapshotMeter("")
	return metrics{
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

		rpcReceived:       m.Counter("rpc_received_bytes"),
		rpcSent:           m.Counter("rpc_sent_bytes"),
		rpcCalls:          m.Counter("rpc_queue_time_num_ops"),
		rpcOpen:           m.Gauge("rpc_num_open_connections"),
		rpcQueueLength:    m.Gauge("rpc_call_queue_length"),
		rpcQueueTime:      m.Gauge("rpc_queue_time_avg_time"),
		rpcProcessingTime: m.Gauge("rpc_processing_time_avg_time"),

		cluster:               newCapacityMetrics(m, "fsns_"),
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

		dataset:       newCapacityMetrics(m, "fsds_"),
		failedVolumes: m.Gauge("fsds_num_failed_volumes"),
		bytesRead:     m.Counter("dna_bytes_read"),
		bytesWritten:  m.Counter("dna_bytes_written"),
	}
}
