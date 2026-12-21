// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"math"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(stats *esStats) {
	m, inv := &c.metrics, &c.inventory
	if len(stats.nodes) > 0 {
		for id, node := range stats.nodes {
			m.nodes.ObserveFields(nodeFields(node), inv.nodes[id])
		}
	} else {
		for _, labels := range inv.nodes {
			m.nodes.observeGap(labels)
		}
	}
	if stats.clusterHealth != nil {
		m.health.ObserveFields(clusterHealthFields(stats.clusterHealth), inv.cluster)
	} else if inv.seenHealth {
		m.health.observeGap(inv.cluster)
	}
	if stats.clusterStats != nil {
		m.stats.ObserveFields(clusterStatsFields(stats.clusterStats), inv.cluster)
	} else if inv.seenStats {
		m.stats.observeGap(inv.cluster)
	}
	if len(stats.indices) > 0 {
		for i := range stats.indices {
			idx := &stats.indices[i]
			m.indices.ObserveFields(indexFields(idx), inv.indices[idx.Index])
		}
	} else {
		for _, labels := range inv.indices {
			m.indices.observeGap(labels)
		}
	}
}

// nodeFields returns the values of the node measure set; newMetrics declares its fields from the keys.
func nodeFields(s *esNodeStats) map[string]metrix.SampleValue {
	inFlightTripped := s.Breakers.InFlightRequests.Tripped + s.Breakers.InFlightRequestsOpenSearch.Tripped
	return map[string]metrix.SampleValue{
		"indices_indexing_index_total":                      s.Indices.Indexing.IndexTotal,
		"indices_indexing_index_current":                    s.Indices.Indexing.IndexCurrent,
		"indices_indexing_index_time_in_millis":             s.Indices.Indexing.IndexTimeInMillis,
		"indices_search_query_total":                        s.Indices.Search.QueryTotal,
		"indices_search_fetch_total":                        s.Indices.Search.FetchTotal,
		"indices_search_query_current":                      s.Indices.Search.QueryCurrent,
		"indices_search_fetch_current":                      s.Indices.Search.FetchCurrent,
		"indices_search_query_time_in_millis":               s.Indices.Search.QueryTimeInMillis,
		"indices_search_fetch_time_in_millis":               s.Indices.Search.FetchTimeInMillis,
		"indices_refresh_total":                             s.Indices.Refresh.Total,
		"indices_refresh_total_time_in_millis":              s.Indices.Refresh.TimeInMillis,
		"indices_flush_total":                               s.Indices.Flush.Total,
		"indices_flush_total_time_in_millis":                s.Indices.Flush.TimeInMillis,
		"indices_fielddata_memory_size_in_bytes":            s.Indices.FieldData.MemorySizeInBytes,
		"indices_fielddata_evictions":                       s.Indices.FieldData.Evictions,
		"indices_segments_count":                            s.Indices.Segments.Count,
		"indices_segments_memory_in_bytes":                  s.Indices.Segments.MemoryInBytes,
		"indices_segments_terms_memory_in_bytes":            s.Indices.Segments.TermsMemoryInBytes,
		"indices_segments_stored_fields_memory_in_bytes":    s.Indices.Segments.StoredFieldsMemoryInBytes,
		"indices_segments_term_vectors_memory_in_bytes":     s.Indices.Segments.TermVectorsMemoryInBytes,
		"indices_segments_norms_memory_in_bytes":            s.Indices.Segments.NormsMemoryInBytes,
		"indices_segments_points_memory_in_bytes":           s.Indices.Segments.PointsMemoryInBytes,
		"indices_segments_doc_values_memory_in_bytes":       s.Indices.Segments.DocValuesMemoryInBytes,
		"indices_segments_index_writer_memory_in_bytes":     s.Indices.Segments.IndexWriterMemoryInBytes,
		"indices_segments_version_map_memory_in_bytes":      s.Indices.Segments.VersionMapMemoryInBytes,
		"indices_segments_fixed_bit_set_memory_in_bytes":    s.Indices.Segments.FixedBitSetMemoryInBytes,
		"indices_translog_operations":                       s.Indices.Translog.Operations,
		"indices_translog_uncommitted_operations":           s.Indices.Translog.UncommittedOperations,
		"indices_translog_size_in_bytes":                    s.Indices.Translog.SizeInBytes,
		"indices_translog_uncommitted_size_in_bytes":        s.Indices.Translog.UncommittedSizeInBytes,
		"process_open_file_descriptors":                     s.Process.OpenFileDescriptors,
		"jvm_mem_heap_used_percent":                         s.JVM.Mem.HeapUsedPercent,
		"jvm_mem_heap_committed_in_bytes":                   s.JVM.Mem.HeapCommittedInBytes,
		"jvm_mem_heap_used_in_bytes":                        s.JVM.Mem.HeapUsedInBytes,
		"jvm_buffer_pools_direct_count":                     s.JVM.BufferPools.Direct.Count,
		"jvm_buffer_pools_mapped_count":                     s.JVM.BufferPools.Mapped.Count,
		"jvm_buffer_pools_direct_total_capacity_in_bytes":   s.JVM.BufferPools.Direct.TotalCapacityInBytes,
		"jvm_buffer_pools_direct_used_in_bytes":             s.JVM.BufferPools.Direct.UsedInBytes,
		"jvm_buffer_pools_mapped_total_capacity_in_bytes":   s.JVM.BufferPools.Mapped.TotalCapacityInBytes,
		"jvm_buffer_pools_mapped_used_in_bytes":             s.JVM.BufferPools.Mapped.UsedInBytes,
		"jvm_gc_collectors_young_collection_count":          s.JVM.GC.Collectors.Young.CollectionCount,
		"jvm_gc_collectors_old_collection_count":            s.JVM.GC.Collectors.Old.CollectionCount,
		"jvm_gc_collectors_young_collection_time_in_millis": s.JVM.GC.Collectors.Young.CollectionTimeInMillis,
		"jvm_gc_collectors_old_collection_time_in_millis":   s.JVM.GC.Collectors.Old.CollectionTimeInMillis,
		"thread_pool_generic_queue":                         s.ThreadPool.Generic.Queue,
		"thread_pool_search_queue":                          s.ThreadPool.Search.Queue,
		"thread_pool_search_throttled_queue":                s.ThreadPool.SearchThrottled.Queue,
		"thread_pool_get_queue":                             s.ThreadPool.Get.Queue,
		"thread_pool_analyze_queue":                         s.ThreadPool.Analyze.Queue,
		"thread_pool_write_queue":                           s.ThreadPool.Write.Queue,
		"thread_pool_snapshot_queue":                        s.ThreadPool.Snapshot.Queue,
		"thread_pool_warmer_queue":                          s.ThreadPool.Warmer.Queue,
		"thread_pool_refresh_queue":                         s.ThreadPool.Refresh.Queue,
		"thread_pool_listener_queue":                        s.ThreadPool.Listener.Queue,
		"thread_pool_fetch_shard_started_queue":             s.ThreadPool.FetchShardStarted.Queue,
		"thread_pool_fetch_shard_store_queue":               s.ThreadPool.FetchShardStore.Queue,
		"thread_pool_flush_queue":                           s.ThreadPool.Flush.Queue,
		"thread_pool_force_merge_queue":                     s.ThreadPool.ForceMerge.Queue,
		"thread_pool_management_queue":                      s.ThreadPool.Management.Queue,
		"thread_pool_generic_rejected":                      s.ThreadPool.Generic.Rejected,
		"thread_pool_search_rejected":                       s.ThreadPool.Search.Rejected,
		"thread_pool_search_throttled_rejected":             s.ThreadPool.SearchThrottled.Rejected,
		"thread_pool_get_rejected":                          s.ThreadPool.Get.Rejected,
		"thread_pool_analyze_rejected":                      s.ThreadPool.Analyze.Rejected,
		"thread_pool_write_rejected":                        s.ThreadPool.Write.Rejected,
		"thread_pool_snapshot_rejected":                     s.ThreadPool.Snapshot.Rejected,
		"thread_pool_warmer_rejected":                       s.ThreadPool.Warmer.Rejected,
		"thread_pool_refresh_rejected":                      s.ThreadPool.Refresh.Rejected,
		"thread_pool_listener_rejected":                     s.ThreadPool.Listener.Rejected,
		"thread_pool_fetch_shard_started_rejected":          s.ThreadPool.FetchShardStarted.Rejected,
		"thread_pool_fetch_shard_store_rejected":            s.ThreadPool.FetchShardStore.Rejected,
		"thread_pool_flush_rejected":                        s.ThreadPool.Flush.Rejected,
		"thread_pool_force_merge_rejected":                  s.ThreadPool.ForceMerge.Rejected,
		"thread_pool_management_rejected":                   s.ThreadPool.Management.Rejected,
		"transport_rx_count":                                s.Transport.RxCount,
		"transport_tx_count":                                s.Transport.TxCount,
		"transport_rx_size_in_bytes":                        s.Transport.RxSizeInBytes,
		"transport_tx_size_in_bytes":                        s.Transport.TxSizeInBytes,
		"http_current_open":                                 s.HTTP.CurrentOpen,
		"breakers_request_tripped":                          s.Breakers.Request.Tripped,
		"breakers_fielddata_tripped":                        s.Breakers.FieldData.Tripped,
		"breakers_in_flight_requests_tripped":               inFlightTripped,
		"breakers_model_inference_tripped":                  s.Breakers.ModelInference.Tripped,
		"breakers_accounting_tripped":                       s.Breakers.Accounting.Tripped,
		"breakers_parent_tripped":                           s.Breakers.Parent.Tripped,
	}
}

func clusterHealthFields(s *esClusterHealth) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"status_green":              flag(s.Status == "green"),
		"status_red":                flag(s.Status == "red"),
		"status_yellow":             flag(s.Status == "yellow"),
		"number_of_nodes":           s.NumOfNodes,
		"number_of_data_nodes":      s.NumOfDataNodes,
		"active_primary_shards":     s.ActivePrimaryShards,
		"active_shards":             s.ActiveShards,
		"relocating_shards":         s.RelocatingShards,
		"initializing_shards":       s.InitializingShards,
		"unassigned_shards":         s.UnassignedShards,
		"delayed_unassigned_shards": s.DelayedUnassignedShards,
		"number_of_pending_tasks":   s.NumOfPendingTasks,
		"number_of_in_flight_fetch": s.NumOfInFlightFetch,
	}
}

func clusterStatsFields(s *esClusterStats) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"indices_count":                     s.Indices.Count,
		"indices_shards_total":              s.Indices.Shards.Total,
		"indices_shards_primaries":          s.Indices.Shards.Primaries,
		"indices_shards_replication":        math.Trunc(s.Indices.Shards.Replication),
		"indices_docs_count":                s.Indices.Docs.Count,
		"indices_store_size_in_bytes":       s.Indices.Store.SizeInBytes,
		"indices_query_cache_hit_count":     s.Indices.QueryCache.HitCount,
		"indices_query_cache_miss_count":    s.Indices.QueryCache.MissCount,
		"nodes_count_coordinating_only":     s.Nodes.Count.CoordinatingOnly,
		"nodes_count_data":                  s.Nodes.Count.Data,
		"nodes_count_data_cold":             s.Nodes.Count.DataCold,
		"nodes_count_data_content":          s.Nodes.Count.DataContent,
		"nodes_count_data_frozen":           s.Nodes.Count.DataFrozen,
		"nodes_count_data_hot":              s.Nodes.Count.DataHot,
		"nodes_count_data_warm":             s.Nodes.Count.DataWarm,
		"nodes_count_ingest":                s.Nodes.Count.Ingest,
		"nodes_count_master":                s.Nodes.Count.Master,
		"nodes_count_ml":                    s.Nodes.Count.ML,
		"nodes_count_remote_cluster_client": s.Nodes.Count.RemoteClusterClient,
		"nodes_count_voting_only":           s.Nodes.Count.VotingOnly,
	}
}

func indexFields(s *esIndexStats) map[string]metrix.SampleValue {
	return map[string]metrix.SampleValue{
		"health_green":        flag(s.Health == "green"),
		"health_red":          flag(s.Health == "red"),
		"health_yellow":       flag(s.Health == "yellow"),
		"shards_count":        parseCount(s.Rep),
		"docs_count":          parseCount(s.DocsCount),
		"store_size_in_bytes": parseStoreSize(s.StoreSize),
	}
}

func flag(active bool) float64 {
	if active {
		return 1
	}
	return 0
}

// storeSizeUnits are the size units of the CAT API, by suffix. Longer suffixes come first: every one ends with "b".
var storeSizeUnits = []struct {
	suffix string
	bytes  float64
}{
	{"kb", 1 << 10},
	{"mb", 1 << 20},
	{"gb", 1 << 30},
	{"tb", 1 << 40},
	{"b", 1},
}

// parseStoreSize returns the bytes of a CAT API size such as "1.5kb", truncated to an integer; 0 for a size it cannot
// parse.
func parseStoreSize(size string) float64 {
	for _, unit := range storeSizeUnits {
		if num, ok := strings.CutSuffix(size, unit.suffix); ok {
			v, _ := strconv.ParseFloat(num, 64)
			return math.Trunc(v * unit.bytes)
		}
	}
	return 0
}

// parseCount returns a CAT API count; 0 for a count it cannot parse.
func parseCount(s string) float64 {
	v, _ := strconv.Atoi(s)
	return float64(v)
}
