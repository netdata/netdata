// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

// The charted statistics, by their names in the /stats response
// (https://docs.riak.com/riak/kv/latest/using/reference/statistics-monitoring/).
// Which ones Riak returns depends on its version and on features such as Search.

// counterStats grow from the start of Riak. The charts show their rates.
var counterStats = []string{
	"node_gets_total",
	"node_puts_total",

	"vnode_counter_update_total",
	"vnode_set_update_total",
	"vnode_map_update_total",

	"search_query_throughput_count",
	"search_index_throughput_count",

	"consistent_gets_total",
	"consistent_puts_total",
}

// gaugeStats are shown as they are: current values, values of the last minute, and the numbers of Search errors since
// the start of Riak.
var gaugeStats = []string{
	"node_get_fsm_time_mean",
	"node_get_fsm_time_median",
	"node_get_fsm_time_95",
	"node_get_fsm_time_99",
	"node_get_fsm_time_100",

	"node_put_fsm_time_mean",
	"node_put_fsm_time_median",
	"node_put_fsm_time_95",
	"node_put_fsm_time_99",
	"node_put_fsm_time_100",

	"object_counter_merge_time_mean",
	"object_counter_merge_time_median",
	"object_counter_merge_time_95",
	"object_counter_merge_time_99",
	"object_counter_merge_time_100",

	"object_set_merge_time_mean",
	"object_set_merge_time_median",
	"object_set_merge_time_95",
	"object_set_merge_time_99",
	"object_set_merge_time_100",

	"object_map_merge_time_mean",
	"object_map_merge_time_median",
	"object_map_merge_time_95",
	"object_map_merge_time_99",
	"object_map_merge_time_100",

	"search_query_latency_min",
	"search_query_latency_median",
	"search_query_latency_95",
	"search_query_latency_99",
	"search_query_latency_999",
	"search_query_latency_max",

	"search_index_latency_min",
	"search_index_latency_median",
	"search_index_latency_95",
	"search_index_latency_99",
	"search_index_latency_999",
	"search_index_latency_max",

	"consistent_get_time_mean",
	"consistent_get_time_median",
	"consistent_get_time_95",
	"consistent_get_time_99",
	"consistent_get_time_100",

	"consistent_put_time_mean",
	"consistent_put_time_median",
	"consistent_put_time_95",
	"consistent_put_time_99",
	"consistent_put_time_100",

	"sys_process_count",
	"memory_processes",
	"memory_processes_used",

	"node_get_fsm_siblings_mean",
	"node_get_fsm_siblings_median",
	"node_get_fsm_siblings_95",
	"node_get_fsm_siblings_99",
	"node_get_fsm_siblings_100",

	"node_get_fsm_objsize_mean",
	"node_get_fsm_objsize_median",
	"node_get_fsm_objsize_95",
	"node_get_fsm_objsize_99",
	"node_get_fsm_objsize_100",

	"riak_search_vnodeq_mean",
	"riak_search_vnodeq_median",
	"riak_search_vnodeq_95",
	"riak_search_vnodeq_99",
	"riak_search_vnodeq_100",

	"search_index_fail_count",
	"search_index_bad_entry_count",
	"search_index_extract_fail_count",

	"pbc_active",
	"read_repairs",

	"node_get_fsm_active",
	"node_put_fsm_active",
	"index_fsm_active",
	"list_fsm_active",

	"node_get_fsm_rejected",
	"node_put_fsm_rejected",
}
