// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Use the chart's measurement semantics. CockroachDB also exposes cumulative
// values such as host network bytes and block cache hits as Prometheus gauges.
var gaugeNames = []string{
	"sys_cpu_combined_percent_normalized",
	"sys_cpu_user_percent",
	"sys_cpu_sys_percent",
	"sys_rss",
	"sys_fd_open",
	"sys_fd_softlimit",
	"sys_uptime",
	"sys_host_disk_iopsinprogress",
	"liveness_livenodes",
	"capacity",
	"capacity_available",
	"capacity_used",
	"sql_conns",
	"sql_ddl_started_count",
	"sql_ddl_count",
	"sql_distsql_queries_active",
	"sql_distsql_flows_active",
	"sql_distsql_flows_queued",
	"livebytes",
	"sysbytes",
	"keybytes",
	"valbytes",
	"keycount",
	"valcount",
	"ranges",
	"ranges_unavailable",
	"ranges_underreplicated",
	"ranges_overreplicated",
	"rocksdb_read_amplification",
	"rocksdb_block_cache_usage",
	"rocksdb_num_sstables",
	"replicas",
	"replicas_quiescent",
	"replicas_leaders",
	"replicas_leaders_not_leaseholders",
	"replicas_leaseholders",
	"rebalancing_queriespersecond",
	"rebalancing_writespersecond",
	"requests_slow_latch",
	"requests_slow_lease",
	"requests_slow_raft",
	"sys_goroutines",
	"sys_go_allocbytes",
	"sys_cgo_allocbytes",
}

var counterNames = []string{
	"sys_cpu_user_ns",
	"sys_cpu_sys_ns",
	"sys_host_disk_read_bytes",
	"sys_host_disk_write_bytes",
	"sys_host_disk_read_count",
	"sys_host_disk_write_count",
	"sys_host_net_recv_bytes",
	"sys_host_net_send_bytes",
	"sys_host_net_recv_packets",
	"sys_host_net_send_packets",
	"liveness_heartbeatsuccesses",
	"liveness_heartbeatfailures",
	"sql_bytesin",
	"sql_bytesout",
	"sql_query_started_count",
	"sql_query_count",
	"sql_failure_count",
	"sql_txn_abort_count",
	"sql_select_started_count",
	"sql_update_started_count",
	"sql_insert_started_count",
	"sql_delete_started_count",
	"sql_select_count",
	"sql_update_count",
	"sql_insert_count",
	"sql_delete_count",
	"sql_txn_begin_started_count",
	"sql_txn_commit_started_count",
	"sql_txn_rollback_started_count",
	"sql_savepoint_started_count",
	"sql_restart_savepoint_started_count",
	"sql_restart_savepoint_release_started_count",
	"sql_restart_savepoint_rollback_started_count",
	"sql_txn_begin_count",
	"sql_txn_commit_count",
	"sql_txn_rollback_count",
	"sql_savepoint_count",
	"sql_restart_savepoint_count",
	"sql_restart_savepoint_release_count",
	"sql_restart_savepoint_rollback_count",
	"txn_commits",
	"txn_commits1PC",
	"txn_aborts",
	"txn_restarts_writetooold",
	"txn_restarts_writetoooldmulti",
	"txn_restarts_serializable",
	"txn_restarts_possiblereplay",
	"txn_restarts_asyncwritefailure",
	"txn_restarts_readwithinuncertainty",
	"txn_restarts_txnaborted",
	"txn_restarts_txnpush",
	"txn_restarts_unknown",
	"range_splits",
	"range_adds",
	"range_removes",
	"range_merges",
	"range_snapshots_generated",
	"range_snapshots_normal_applied",
	"range_snapshots_learner_applied",
	"range_snapshots_preemptive_applied",
	"rocksdb_compactions",
	"rocksdb_flushes",
	"rocksdb_block_cache_hits",
	"rocksdb_block_cache_misses",
	"queue_gc_process_failure",
	"queue_replicagc_process_failure",
	"queue_replicate_process_failure",
	"queue_split_process_failure",
	"queue_consistency_process_failure",
	"queue_raftlog_process_failure",
	"queue_raftsnapshot_process_failure",
	"queue_tsmaintenance_process_failure",
	"timeseries_write_samples",
	"timeseries_write_errors",
	"timeseries_write_bytes",
	"sys_cgocalls",
	"sys_gc_count",
	"sys_gc_pause_ns",
}

type collectorMetrics struct {
	gauges   map[string]metrix.SnapshotGauge
	counters map[string]metrix.SnapshotCounter

	usableCapacity    metrix.SnapshotGauge
	unusableCapacity  metrix.SnapshotGauge
	usedPercent       metrix.SnapshotGauge
	usableUsedPercent metrix.SnapshotGauge
	cacheHitRate      metrix.SnapshotGauge
	activeReplicas    metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	m := &collectorMetrics{
		gauges:            make(map[string]metrix.SnapshotGauge, len(gaugeNames)),
		counters:          make(map[string]metrix.SnapshotCounter, len(counterNames)),
		usableCapacity:    meter.Gauge("capacity_usable"),
		unusableCapacity:  meter.Gauge("capacity_unusable"),
		usedPercent:       meter.Gauge("capacity_used_percent"),
		usableUsedPercent: meter.Gauge("capacity_usable_used_percent"),
		cacheHitRate:      meter.Gauge("rocksdb_block_cache_hit_rate"),
		activeReplicas:    meter.Gauge("replicas_active"),
	}
	for _, name := range gaugeNames {
		m.gauges[name] = meter.Gauge(name)
	}
	for _, name := range counterNames {
		m.counters[name] = meter.Counter(name)
	}
	return m
}
