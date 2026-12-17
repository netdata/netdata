// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/prometheus"
)

// precision keeps three decimals of a fractional value. charts.yaml divides by it.
const precision = 1000

// The metrics charted as reported, under the names of the endpoint. The lists follow what a metric measures, not its
// declared type: CockroachDB declares totals such as host network bytes and block cache hits as gauges.
var (
	gaugeNames = []string{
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
		"sql_ddl_started_count", // charted as totals, unlike the other statement counts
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
		"requests_slow_latch",
		"requests_slow_lease",
		"requests_slow_raft",
		"sys_goroutines",
		"sys_go_allocbytes",
		"sys_cgo_allocbytes",
	}

	// fractionFactors are the gauges with decimals and what turns each into the units of its chart.
	fractionFactors = map[string]float64{
		"sys_cpu_combined_percent_normalized": 100, // CPU shares are reported as 0-1
		"sys_cpu_user_percent":                100,
		"sys_cpu_sys_percent":                 100,
		"rebalancing_queriespersecond":        1,
		"rebalancing_writespersecond":         1,
	}

	counterNames = []string{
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
)

type collectorMetrics struct {
	gauges    map[string]metrix.SnapshotGauge   // by gaugeNames
	fractions map[string]fractionGauge          // by fractionFactors
	counters  map[string]metrix.SnapshotCounter // by counterNames

	usableCapacity            metrix.SnapshotGauge
	usableCapacityUsedPercent metrix.SnapshotGauge
	unusableCapacity          metrix.SnapshotGauge
	capacityUsedPercent       metrix.SnapshotGauge

	blockCacheHitRate metrix.SnapshotGauge
	activeReplicas    metrix.SnapshotGauge
}

type fractionGauge struct {
	gauge  metrix.SnapshotGauge
	factor float64
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	gauges := make(map[string]metrix.SnapshotGauge, len(gaugeNames))
	for _, name := range gaugeNames {
		gauges[name] = meter.Gauge(name)
	}
	fractions := make(map[string]fractionGauge, len(fractionFactors))
	for name, factor := range fractionFactors {
		fractions[name] = fractionGauge{
			gauge:  meter.Gauge(name),
			factor: factor,
		}
	}
	counters := make(map[string]metrix.SnapshotCounter, len(counterNames))
	for _, name := range counterNames {
		counters[name] = meter.Counter(name)
	}

	return &collectorMetrics{
		gauges:    gauges,
		fractions: fractions,
		counters:  counters,

		usableCapacity:            meter.Gauge("capacity_usable"),
		usableCapacityUsedPercent: meter.Gauge("capacity_usable_used_percent"),
		unusableCapacity:          meter.Gauge("capacity_unusable"),
		capacityUsedPercent:       meter.Gauge("capacity_used_percent"),

		blockCacheHitRate: meter.Gauge("rocksdb_block_cache_hit_rate"),
		activeReplicas:    meter.Gauge("replicas_active"),
	}
}

// hasAny reports whether a scrape has at least one metric to chart.
func (mx *collectorMetrics) hasAny(series prometheus.Series) bool {
	return hasAnyOf(series, mx.gauges) || hasAnyOf(series, mx.fractions) || hasAnyOf(series, mx.counters)
}

func hasAnyOf[T any](series prometheus.Series, instruments map[string]T) bool {
	for name := range instruments {
		if len(series.FindByName(name)) != 0 {
			return true
		}
	}
	return false
}
