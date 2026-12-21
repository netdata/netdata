// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter                         metrix.SnapshotMeter
	nodes, health, stats, indices readings
}

// Only snapshot measure set gauges can keep every chart alive with gaps when a
// request fails. The template marks cumulative fields as incremental.
type readings struct {
	metrix.SnapshotMeasureSetGauge
	gap metrix.MeasureSetPoint
}

func newReadings(meter metrix.SnapshotMeter, name string, names ...string) readings {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	gap := make([]metrix.SampleValue, len(names))
	for i, key := range names {
		fields[i].Name = key
		gap[i] = math.NaN()
	}
	return readings{
		SnapshotMeasureSetGauge: meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(fields...)),
		gap:                     metrix.MeasureSetPoint{Values: gap},
	}
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter: meter,
		nodes: newReadings(meter, "node",
			"indices_indexing_index_total", "indices_indexing_index_current",
			"indices_indexing_index_time_in_millis", "indices_search_query_total",
			"indices_search_fetch_total", "indices_search_query_current",
			"indices_search_fetch_current", "indices_search_query_time_in_millis",
			"indices_search_fetch_time_in_millis", "indices_refresh_total",
			"indices_refresh_total_time_in_millis", "indices_flush_total",
			"indices_flush_total_time_in_millis", "indices_fielddata_memory_size_in_bytes",
			"indices_fielddata_evictions", "indices_segments_count",
			"indices_segments_memory_in_bytes", "indices_segments_terms_memory_in_bytes",
			"indices_segments_stored_fields_memory_in_bytes",
			"indices_segments_term_vectors_memory_in_bytes",
			"indices_segments_norms_memory_in_bytes", "indices_segments_points_memory_in_bytes",
			"indices_segments_doc_values_memory_in_bytes",
			"indices_segments_index_writer_memory_in_bytes",
			"indices_segments_version_map_memory_in_bytes",
			"indices_segments_fixed_bit_set_memory_in_bytes", "indices_translog_operations",
			"indices_translog_uncommitted_operations", "indices_translog_size_in_bytes",
			"indices_translog_uncommitted_size_in_bytes", "process_open_file_descriptors",
			"jvm_mem_heap_used_percent", "jvm_mem_heap_committed_in_bytes",
			"jvm_mem_heap_used_in_bytes", "jvm_buffer_pools_direct_count",
			"jvm_buffer_pools_mapped_count", "jvm_buffer_pools_direct_total_capacity_in_bytes",
			"jvm_buffer_pools_direct_used_in_bytes",
			"jvm_buffer_pools_mapped_total_capacity_in_bytes",
			"jvm_buffer_pools_mapped_used_in_bytes", "jvm_gc_collectors_young_collection_count",
			"jvm_gc_collectors_old_collection_count",
			"jvm_gc_collectors_young_collection_time_in_millis",
			"jvm_gc_collectors_old_collection_time_in_millis", "thread_pool_generic_queue",
			"thread_pool_search_queue", "thread_pool_search_throttled_queue",
			"thread_pool_get_queue", "thread_pool_analyze_queue", "thread_pool_write_queue",
			"thread_pool_snapshot_queue", "thread_pool_warmer_queue", "thread_pool_refresh_queue",
			"thread_pool_listener_queue", "thread_pool_fetch_shard_started_queue",
			"thread_pool_fetch_shard_store_queue", "thread_pool_flush_queue",
			"thread_pool_force_merge_queue", "thread_pool_management_queue",
			"thread_pool_generic_rejected", "thread_pool_search_rejected",
			"thread_pool_search_throttled_rejected", "thread_pool_get_rejected",
			"thread_pool_analyze_rejected", "thread_pool_write_rejected",
			"thread_pool_snapshot_rejected", "thread_pool_warmer_rejected",
			"thread_pool_refresh_rejected", "thread_pool_listener_rejected",
			"thread_pool_fetch_shard_started_rejected", "thread_pool_fetch_shard_store_rejected",
			"thread_pool_flush_rejected", "thread_pool_force_merge_rejected",
			"thread_pool_management_rejected", "transport_rx_count", "transport_tx_count",
			"transport_rx_size_in_bytes", "transport_tx_size_in_bytes", "http_current_open",
			"breakers_request_tripped", "breakers_fielddata_tripped",
			"breakers_in_flight_requests_tripped", "breakers_model_inference_tripped",
			"breakers_accounting_tripped", "breakers_parent_tripped",
		),
		health: newReadings(meter, "cluster_health",
			"status_green", "status_red", "status_yellow", "number_of_nodes", "number_of_data_nodes",
			"active_primary_shards", "active_shards", "relocating_shards", "initializing_shards",
			"unassigned_shards", "delayed_unassigned_shards", "number_of_pending_tasks",
			"number_of_in_flight_fetch",
		),
		stats: newReadings(meter, "cluster_stats",
			"indices_count", "indices_shards_total", "indices_shards_primaries",
			"indices_shards_replication", "indices_docs_count", "indices_store_size_in_bytes",
			"indices_query_cache_hit_count", "indices_query_cache_miss_count",
			"nodes_count_coordinating_only", "nodes_count_data", "nodes_count_data_cold",
			"nodes_count_data_content", "nodes_count_data_frozen", "nodes_count_data_hot",
			"nodes_count_data_warm", "nodes_count_ingest", "nodes_count_master", "nodes_count_ml",
			"nodes_count_remote_cluster_client", "nodes_count_voting_only",
		),
		indices: newReadings(meter, "index",
			"health_green", "health_red", "health_yellow", "shards_count", "docs_count",
			"store_size_in_bytes",
		),
	}
}
