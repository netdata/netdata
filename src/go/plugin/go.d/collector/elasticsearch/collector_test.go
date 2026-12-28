// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataVer842NodesLocalStats, _ = os.ReadFile("testdata/v8.4.2/nodes_local_stats.json")
	dataVer842NodesStats, _      = os.ReadFile("testdata/v8.4.2/nodes_stats.json")
	dataVer842ClusterHealth, _   = os.ReadFile("testdata/v8.4.2/cluster_health.json")
	dataVer842ClusterStats, _    = os.ReadFile("testdata/v8.4.2/cluster_stats.json")
	dataVer842CatIndicesStats, _ = os.ReadFile("testdata/v8.4.2/cat_indices_stats.json")
	dataVer842Info, _            = os.ReadFile("testdata/v8.4.2/info.json")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":            dataConfigJSON,
		"dataConfigYAML":            dataConfigYAML,
		"dataVer842NodesLocalStats": dataVer842NodesLocalStats,
		"dataVer842NodesStats":      dataVer842NodesStats,
		"dataVer842ClusterHealth":   dataVer842ClusterHealth,
		"dataVer842ClusterStats":    dataVer842ClusterStats,
		"dataVer842CatIndicesStats": dataVer842CatIndicesStats,
		"dataVer842Info":            dataVer842Info,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		set     func(cfg *Config)
		wantErr string
	}{
		"default": {
			set: func(*Config) {},
		},
		"all stats": {
			set: func(cfg *Config) { cfg.CollectIndicesStats = true },
		},
		"only node stats": {
			set: func(cfg *Config) {
				cfg.CollectClusterHealth = false
				cfg.CollectClusterStats = false
			},
		},
		"URL not set": {
			set:     func(cfg *Config) { cfg.URL = "" },
			wantErr: "URL not set",
		},
		"URL without scheme": {
			set:     func(cfg *Config) { cfg.URL = "127.0.0.1:9200" },
			wantErr: "cannot be parsed",
		},
		"invalid TLS CA": {
			set:     func(cfg *Config) { cfg.TLSCA = "testdata/tls" },
			wantErr: "init HTTP client",
		},
		"all API calls are disabled": {
			set: func(cfg *Config) {
				cfg.CollectNodeStats = false
				cfg.CollectClusterHealth = false
				cfg.CollectClusterStats = false
			},
			wantErr: "all API calls are disabled",
		},
		"only index stats in cluster mode": {
			set: func(cfg *Config) {
				cfg.ClusterMode = true
				cfg.CollectNodeStats = false
				cfg.CollectClusterHealth = false
				cfg.CollectClusterStats = false
				cfg.CollectIndicesStats = true
			},
			wantErr: "all API calls are disabled",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.set(&c.Config)

			err := c.Init(t.Context())

			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		handler  http.HandlerFunc // nil: the server is gone
		wantFail bool
	}{
		"valid data": {
			handler: serveStats,
		},
		"invalid data": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte("hello and\n goodbye"))
			},
			wantFail: true,
		},
		"404": {
			handler:  http.NotFound,
			wantFail: true,
		},
		"connection refused": {
			wantFail: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.handler != nil {
				testServer(t, c, test.handler)
			} else {
				srv := httptest.NewServer(http.NotFoundHandler())
				srv.Close()
				c.URL = srv.URL
				require.NoError(t, c.Init(t.Context()))
				t.Cleanup(func() { c.Cleanup(t.Context()) })
			}

			if test.wantFail {
				assert.Error(t, c.Check(t.Context()))
			} else {
				assert.NoError(t, c.Check(t.Context()))
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		clusterMode, nodes, health, stats, indices bool
		want                                       map[string]map[string]float64
	}{
		"8.4.2 all nodes stats": {
			clusterMode: true,
			nodes:       true,
			want: map[string]map[string]float64{
				"Klg1CjgMTouentQcJlRGuA": {
					"node_breakers_accounting_tripped":                       0,
					"node_breakers_fielddata_tripped":                        0,
					"node_breakers_in_flight_requests_tripped":               0,
					"node_breakers_model_inference_tripped":                  0,
					"node_breakers_parent_tripped":                           0,
					"node_breakers_request_tripped":                          0,
					"node_http_current_open":                                 75,
					"node_indices_fielddata_evictions":                       0,
					"node_indices_fielddata_memory_size_in_bytes":            600,
					"node_indices_flush_total":                               35130,
					"node_indices_flush_total_time_in_millis":                22204637,
					"node_indices_indexing_index_current":                    0,
					"node_indices_indexing_index_time_in_millis":             1100012973,
					"node_indices_indexing_index_total":                      3667364815,
					"node_indices_refresh_total":                             7720800,
					"node_indices_refresh_total_time_in_millis":              94297737,
					"node_indices_search_fetch_current":                      0,
					"node_indices_search_fetch_time_in_millis":               21316723,
					"node_indices_search_fetch_total":                        42642621,
					"node_indices_search_query_current":                      0,
					"node_indices_search_query_time_in_millis":               51262303,
					"node_indices_search_query_total":                        166820275,
					"node_indices_segments_count":                            320,
					"node_indices_segments_doc_values_memory_in_bytes":       0,
					"node_indices_segments_fixed_bit_set_memory_in_bytes":    1904,
					"node_indices_segments_index_writer_memory_in_bytes":     262022568,
					"node_indices_segments_memory_in_bytes":                  0,
					"node_indices_segments_norms_memory_in_bytes":            0,
					"node_indices_segments_points_memory_in_bytes":           0,
					"node_indices_segments_stored_fields_memory_in_bytes":    0,
					"node_indices_segments_term_vectors_memory_in_bytes":     0,
					"node_indices_segments_terms_memory_in_bytes":            0,
					"node_indices_segments_version_map_memory_in_bytes":      49200018,
					"node_indices_translog_operations":                       352376,
					"node_indices_translog_size_in_bytes":                    447695989,
					"node_indices_translog_uncommitted_operations":           352376,
					"node_indices_translog_uncommitted_size_in_bytes":        447695989,
					"node_jvm_buffer_pools_direct_count":                     94,
					"node_jvm_buffer_pools_direct_total_capacity_in_bytes":   4654848,
					"node_jvm_buffer_pools_direct_used_in_bytes":             4654850,
					"node_jvm_buffer_pools_mapped_count":                     858,
					"node_jvm_buffer_pools_mapped_total_capacity_in_bytes":   103114998135,
					"node_jvm_buffer_pools_mapped_used_in_bytes":             103114998135,
					"node_jvm_gc_collectors_old_collection_count":            0,
					"node_jvm_gc_collectors_old_collection_time_in_millis":   0,
					"node_jvm_gc_collectors_young_collection_count":          78652,
					"node_jvm_gc_collectors_young_collection_time_in_millis": 6014274,
					"node_jvm_mem_heap_committed_in_bytes":                   7864320000,
					"node_jvm_mem_heap_used_in_bytes":                        5059735552,
					"node_jvm_mem_heap_used_percent":                         64,
					"node_process_open_file_descriptors":                     1156,
					"node_thread_pool_analyze_queue":                         0,
					"node_thread_pool_analyze_rejected":                      0,
					"node_thread_pool_fetch_shard_started_queue":             0,
					"node_thread_pool_fetch_shard_started_rejected":          0,
					"node_thread_pool_fetch_shard_store_queue":               0,
					"node_thread_pool_fetch_shard_store_rejected":            0,
					"node_thread_pool_flush_queue":                           0,
					"node_thread_pool_flush_rejected":                        0,
					"node_thread_pool_force_merge_queue":                     0,
					"node_thread_pool_force_merge_rejected":                  0,
					"node_thread_pool_generic_queue":                         0,
					"node_thread_pool_generic_rejected":                      0,
					"node_thread_pool_get_queue":                             0,
					"node_thread_pool_get_rejected":                          0,
					"node_thread_pool_listener_queue":                        0,
					"node_thread_pool_listener_rejected":                     0,
					"node_thread_pool_management_queue":                      0,
					"node_thread_pool_management_rejected":                   0,
					"node_thread_pool_refresh_queue":                         0,
					"node_thread_pool_refresh_rejected":                      0,
					"node_thread_pool_search_queue":                          0,
					"node_thread_pool_search_rejected":                       0,
					"node_thread_pool_search_throttled_queue":                0,
					"node_thread_pool_search_throttled_rejected":             0,
					"node_thread_pool_snapshot_queue":                        0,
					"node_thread_pool_snapshot_rejected":                     0,
					"node_thread_pool_warmer_queue":                          0,
					"node_thread_pool_warmer_rejected":                       0,
					"node_thread_pool_write_queue":                           0,
					"node_thread_pool_write_rejected":                        0,
					"node_transport_rx_count":                                1300324276,
					"node_transport_rx_size_in_bytes":                        1789333458217,
					"node_transport_tx_count":                                1300324275,
					"node_transport_tx_size_in_bytes":                        2927487680282,
				},
				"k_AifYMWQTykjUq3pgE_-w": {
					"node_breakers_accounting_tripped":                       0,
					"node_breakers_fielddata_tripped":                        0,
					"node_breakers_in_flight_requests_tripped":               0,
					"node_breakers_model_inference_tripped":                  0,
					"node_breakers_parent_tripped":                           0,
					"node_breakers_request_tripped":                          0,
					"node_http_current_open":                                 14,
					"node_indices_fielddata_evictions":                       0,
					"node_indices_fielddata_memory_size_in_bytes":            0,
					"node_indices_flush_total":                               0,
					"node_indices_flush_total_time_in_millis":                0,
					"node_indices_indexing_index_current":                    0,
					"node_indices_indexing_index_time_in_millis":             0,
					"node_indices_indexing_index_total":                      0,
					"node_indices_refresh_total":                             0,
					"node_indices_refresh_total_time_in_millis":              0,
					"node_indices_search_fetch_current":                      0,
					"node_indices_search_fetch_time_in_millis":               0,
					"node_indices_search_fetch_total":                        0,
					"node_indices_search_query_current":                      0,
					"node_indices_search_query_time_in_millis":               0,
					"node_indices_search_query_total":                        0,
					"node_indices_segments_count":                            0,
					"node_indices_segments_doc_values_memory_in_bytes":       0,
					"node_indices_segments_fixed_bit_set_memory_in_bytes":    0,
					"node_indices_segments_index_writer_memory_in_bytes":     0,
					"node_indices_segments_memory_in_bytes":                  0,
					"node_indices_segments_norms_memory_in_bytes":            0,
					"node_indices_segments_points_memory_in_bytes":           0,
					"node_indices_segments_stored_fields_memory_in_bytes":    0,
					"node_indices_segments_term_vectors_memory_in_bytes":     0,
					"node_indices_segments_terms_memory_in_bytes":            0,
					"node_indices_segments_version_map_memory_in_bytes":      0,
					"node_indices_translog_operations":                       0,
					"node_indices_translog_size_in_bytes":                    0,
					"node_indices_translog_uncommitted_operations":           0,
					"node_indices_translog_uncommitted_size_in_bytes":        0,
					"node_jvm_buffer_pools_direct_count":                     19,
					"node_jvm_buffer_pools_direct_total_capacity_in_bytes":   2142214,
					"node_jvm_buffer_pools_direct_used_in_bytes":             2142216,
					"node_jvm_buffer_pools_mapped_count":                     0,
					"node_jvm_buffer_pools_mapped_total_capacity_in_bytes":   0,
					"node_jvm_buffer_pools_mapped_used_in_bytes":             0,
					"node_jvm_gc_collectors_old_collection_count":            0,
					"node_jvm_gc_collectors_old_collection_time_in_millis":   0,
					"node_jvm_gc_collectors_young_collection_count":          342994,
					"node_jvm_gc_collectors_young_collection_time_in_millis": 768917,
					"node_jvm_mem_heap_committed_in_bytes":                   281018368,
					"node_jvm_mem_heap_used_in_bytes":                        178362704,
					"node_jvm_mem_heap_used_percent":                         63,
					"node_process_open_file_descriptors":                     557,
					"node_thread_pool_analyze_queue":                         0,
					"node_thread_pool_analyze_rejected":                      0,
					"node_thread_pool_fetch_shard_started_queue":             0,
					"node_thread_pool_fetch_shard_started_rejected":          0,
					"node_thread_pool_fetch_shard_store_queue":               0,
					"node_thread_pool_fetch_shard_store_rejected":            0,
					"node_thread_pool_flush_queue":                           0,
					"node_thread_pool_flush_rejected":                        0,
					"node_thread_pool_force_merge_queue":                     0,
					"node_thread_pool_force_merge_rejected":                  0,
					"node_thread_pool_generic_queue":                         0,
					"node_thread_pool_generic_rejected":                      0,
					"node_thread_pool_get_queue":                             0,
					"node_thread_pool_get_rejected":                          0,
					"node_thread_pool_listener_queue":                        0,
					"node_thread_pool_listener_rejected":                     0,
					"node_thread_pool_management_queue":                      0,
					"node_thread_pool_management_rejected":                   0,
					"node_thread_pool_refresh_queue":                         0,
					"node_thread_pool_refresh_rejected":                      0,
					"node_thread_pool_search_queue":                          0,
					"node_thread_pool_search_rejected":                       0,
					"node_thread_pool_search_throttled_queue":                0,
					"node_thread_pool_search_throttled_rejected":             0,
					"node_thread_pool_snapshot_queue":                        0,
					"node_thread_pool_snapshot_rejected":                     0,
					"node_thread_pool_warmer_queue":                          0,
					"node_thread_pool_warmer_rejected":                       0,
					"node_thread_pool_write_queue":                           0,
					"node_thread_pool_write_rejected":                        0,
					"node_transport_rx_count":                                107632996,
					"node_transport_rx_size_in_bytes":                        180620082152,
					"node_transport_tx_count":                                107633007,
					"node_transport_tx_size_in_bytes":                        420999501235,
				},
				"tk_U7GMCRkCG4FoOvusrng": {
					"node_breakers_accounting_tripped":                       0,
					"node_breakers_fielddata_tripped":                        0,
					"node_breakers_in_flight_requests_tripped":               0,
					"node_breakers_model_inference_tripped":                  0,
					"node_breakers_parent_tripped":                           93,
					"node_breakers_request_tripped":                          1,
					"node_http_current_open":                                 84,
					"node_indices_fielddata_evictions":                       0,
					"node_indices_fielddata_memory_size_in_bytes":            0,
					"node_indices_flush_total":                               67895,
					"node_indices_flush_total_time_in_millis":                81917283,
					"node_indices_indexing_index_current":                    0,
					"node_indices_indexing_index_time_in_millis":             1244633519,
					"node_indices_indexing_index_total":                      6550378755,
					"node_indices_refresh_total":                             12359783,
					"node_indices_refresh_total_time_in_millis":              300152615,
					"node_indices_search_fetch_current":                      0,
					"node_indices_search_fetch_time_in_millis":               24517851,
					"node_indices_search_fetch_total":                        25105951,
					"node_indices_search_query_current":                      0,
					"node_indices_search_query_time_in_millis":               158980385,
					"node_indices_search_query_total":                        157912598,
					"node_indices_segments_count":                            291,
					"node_indices_segments_doc_values_memory_in_bytes":       0,
					"node_indices_segments_fixed_bit_set_memory_in_bytes":    55672,
					"node_indices_segments_index_writer_memory_in_bytes":     57432664,
					"node_indices_segments_memory_in_bytes":                  0,
					"node_indices_segments_norms_memory_in_bytes":            0,
					"node_indices_segments_points_memory_in_bytes":           0,
					"node_indices_segments_stored_fields_memory_in_bytes":    0,
					"node_indices_segments_term_vectors_memory_in_bytes":     0,
					"node_indices_segments_terms_memory_in_bytes":            0,
					"node_indices_segments_version_map_memory_in_bytes":      568,
					"node_indices_translog_operations":                       1449698,
					"node_indices_translog_size_in_bytes":                    1214204014,
					"node_indices_translog_uncommitted_operations":           1449698,
					"node_indices_translog_uncommitted_size_in_bytes":        1214204014,
					"node_jvm_buffer_pools_direct_count":                     90,
					"node_jvm_buffer_pools_direct_total_capacity_in_bytes":   4571711,
					"node_jvm_buffer_pools_direct_used_in_bytes":             4571713,
					"node_jvm_buffer_pools_mapped_count":                     831,
					"node_jvm_buffer_pools_mapped_total_capacity_in_bytes":   99844219805,
					"node_jvm_buffer_pools_mapped_used_in_bytes":             99844219805,
					"node_jvm_gc_collectors_old_collection_count":            1,
					"node_jvm_gc_collectors_old_collection_time_in_millis":   796,
					"node_jvm_gc_collectors_young_collection_count":          139959,
					"node_jvm_gc_collectors_young_collection_time_in_millis": 3581668,
					"node_jvm_mem_heap_committed_in_bytes":                   7864320000,
					"node_jvm_mem_heap_used_in_bytes":                        1884124192,
					"node_jvm_mem_heap_used_percent":                         23,
					"node_process_open_file_descriptors":                     1180,
					"node_thread_pool_analyze_queue":                         0,
					"node_thread_pool_analyze_rejected":                      0,
					"node_thread_pool_fetch_shard_started_queue":             0,
					"node_thread_pool_fetch_shard_started_rejected":          0,
					"node_thread_pool_fetch_shard_store_queue":               0,
					"node_thread_pool_fetch_shard_store_rejected":            0,
					"node_thread_pool_flush_queue":                           0,
					"node_thread_pool_flush_rejected":                        0,
					"node_thread_pool_force_merge_queue":                     0,
					"node_thread_pool_force_merge_rejected":                  0,
					"node_thread_pool_generic_queue":                         0,
					"node_thread_pool_generic_rejected":                      0,
					"node_thread_pool_get_queue":                             0,
					"node_thread_pool_get_rejected":                          0,
					"node_thread_pool_listener_queue":                        0,
					"node_thread_pool_listener_rejected":                     0,
					"node_thread_pool_management_queue":                      0,
					"node_thread_pool_management_rejected":                   0,
					"node_thread_pool_refresh_queue":                         0,
					"node_thread_pool_refresh_rejected":                      0,
					"node_thread_pool_search_queue":                          0,
					"node_thread_pool_search_rejected":                       0,
					"node_thread_pool_search_throttled_queue":                0,
					"node_thread_pool_search_throttled_rejected":             0,
					"node_thread_pool_snapshot_queue":                        0,
					"node_thread_pool_snapshot_rejected":                     0,
					"node_thread_pool_warmer_queue":                          0,
					"node_thread_pool_warmer_rejected":                       0,
					"node_thread_pool_write_queue":                           0,
					"node_thread_pool_write_rejected":                        0,
					"node_transport_rx_count":                                2167879292,
					"node_transport_rx_size_in_bytes":                        4905919297323,
					"node_transport_tx_count":                                2167879293,
					"node_transport_tx_size_in_bytes":                        2964638852652,
				},
			},
		},
		"8.4.2 local node stats": {
			nodes: true,
			want: map[string]map[string]float64{
				"Klg1CjgMTouentQcJlRGuA": {
					"node_breakers_accounting_tripped":                       0,
					"node_breakers_fielddata_tripped":                        0,
					"node_breakers_in_flight_requests_tripped":               0,
					"node_breakers_model_inference_tripped":                  0,
					"node_breakers_parent_tripped":                           0,
					"node_breakers_request_tripped":                          0,
					"node_http_current_open":                                 73,
					"node_indices_fielddata_evictions":                       0,
					"node_indices_fielddata_memory_size_in_bytes":            600,
					"node_indices_flush_total":                               35134,
					"node_indices_flush_total_time_in_millis":                22213090,
					"node_indices_indexing_index_current":                    1,
					"node_indices_indexing_index_time_in_millis":             1100149051,
					"node_indices_indexing_index_total":                      3667793202,
					"node_indices_refresh_total":                             7721472,
					"node_indices_refresh_total_time_in_millis":              94304142,
					"node_indices_search_fetch_current":                      0,
					"node_indices_search_fetch_time_in_millis":               21316820,
					"node_indices_search_fetch_total":                        42645288,
					"node_indices_search_query_current":                      0,
					"node_indices_search_query_time_in_millis":               51265805,
					"node_indices_search_query_total":                        166823028,
					"node_indices_segments_count":                            307,
					"node_indices_segments_doc_values_memory_in_bytes":       0,
					"node_indices_segments_fixed_bit_set_memory_in_bytes":    2008,
					"node_indices_segments_index_writer_memory_in_bytes":     240481008,
					"node_indices_segments_memory_in_bytes":                  0,
					"node_indices_segments_norms_memory_in_bytes":            0,
					"node_indices_segments_points_memory_in_bytes":           0,
					"node_indices_segments_stored_fields_memory_in_bytes":    0,
					"node_indices_segments_term_vectors_memory_in_bytes":     0,
					"node_indices_segments_terms_memory_in_bytes":            0,
					"node_indices_segments_version_map_memory_in_bytes":      44339216,
					"node_indices_translog_operations":                       362831,
					"node_indices_translog_size_in_bytes":                    453491882,
					"node_indices_translog_uncommitted_operations":           362831,
					"node_indices_translog_uncommitted_size_in_bytes":        453491882,
					"node_jvm_buffer_pools_direct_count":                     94,
					"node_jvm_buffer_pools_direct_total_capacity_in_bytes":   4654848,
					"node_jvm_buffer_pools_direct_used_in_bytes":             4654850,
					"node_jvm_buffer_pools_mapped_count":                     844,
					"node_jvm_buffer_pools_mapped_total_capacity_in_bytes":   103411995802,
					"node_jvm_buffer_pools_mapped_used_in_bytes":             103411995802,
					"node_jvm_gc_collectors_old_collection_count":            0,
					"node_jvm_gc_collectors_old_collection_time_in_millis":   0,
					"node_jvm_gc_collectors_young_collection_count":          78661,
					"node_jvm_gc_collectors_young_collection_time_in_millis": 6014901,
					"node_jvm_mem_heap_committed_in_bytes":                   7864320000,
					"node_jvm_mem_heap_used_in_bytes":                        4337402488,
					"node_jvm_mem_heap_used_percent":                         55,
					"node_process_open_file_descriptors":                     1149,
					"node_thread_pool_analyze_queue":                         0,
					"node_thread_pool_analyze_rejected":                      0,
					"node_thread_pool_fetch_shard_started_queue":             0,
					"node_thread_pool_fetch_shard_started_rejected":          0,
					"node_thread_pool_fetch_shard_store_queue":               0,
					"node_thread_pool_fetch_shard_store_rejected":            0,
					"node_thread_pool_flush_queue":                           0,
					"node_thread_pool_flush_rejected":                        0,
					"node_thread_pool_force_merge_queue":                     0,
					"node_thread_pool_force_merge_rejected":                  0,
					"node_thread_pool_generic_queue":                         0,
					"node_thread_pool_generic_rejected":                      0,
					"node_thread_pool_get_queue":                             0,
					"node_thread_pool_get_rejected":                          0,
					"node_thread_pool_listener_queue":                        0,
					"node_thread_pool_listener_rejected":                     0,
					"node_thread_pool_management_queue":                      0,
					"node_thread_pool_management_rejected":                   0,
					"node_thread_pool_refresh_queue":                         0,
					"node_thread_pool_refresh_rejected":                      0,
					"node_thread_pool_search_queue":                          0,
					"node_thread_pool_search_rejected":                       0,
					"node_thread_pool_search_throttled_queue":                0,
					"node_thread_pool_search_throttled_rejected":             0,
					"node_thread_pool_snapshot_queue":                        0,
					"node_thread_pool_snapshot_rejected":                     0,
					"node_thread_pool_warmer_queue":                          0,
					"node_thread_pool_warmer_rejected":                       0,
					"node_thread_pool_write_queue":                           0,
					"node_thread_pool_write_rejected":                        0,
					"node_transport_rx_count":                                1300468666,
					"node_transport_rx_size_in_bytes":                        1789647854011,
					"node_transport_tx_count":                                1300468665,
					"node_transport_tx_size_in_bytes":                        2927853534431,
				},
			},
		},
		"8.4.2 only cluster_health": {
			health: true,
			want: map[string]map[string]float64{
				"cluster": {
					"cluster_health_active_primary_shards":     97,
					"cluster_health_active_shards":             194,
					"cluster_health_delayed_unassigned_shards": 0,
					"cluster_health_initializing_shards":       0,
					"cluster_health_number_of_data_nodes":      2,
					"cluster_health_number_of_in_flight_fetch": 0,
					"cluster_health_number_of_nodes":           3,
					"cluster_health_number_of_pending_tasks":   0,
					"cluster_health_relocating_shards":         0,
					"cluster_health_status_green":              1,
					"cluster_health_status_red":                0,
					"cluster_health_status_yellow":             0,
					"cluster_health_unassigned_shards":         0,
				},
			},
		},
		"8.4.2 only cluster_stats": {
			stats: true,
			want: map[string]map[string]float64{
				"cluster": {
					"cluster_stats_indices_count":                     97,
					"cluster_stats_indices_docs_count":                402750703,
					"cluster_stats_indices_query_cache_hit_count":     96838726,
					"cluster_stats_indices_query_cache_miss_count":    587768226,
					"cluster_stats_indices_shards_primaries":          97,
					"cluster_stats_indices_shards_replication":        1,
					"cluster_stats_indices_shards_total":              194,
					"cluster_stats_indices_store_size_in_bytes":       380826136962,
					"cluster_stats_nodes_count_coordinating_only":     0,
					"cluster_stats_nodes_count_data":                  0,
					"cluster_stats_nodes_count_data_cold":             0,
					"cluster_stats_nodes_count_data_content":          2,
					"cluster_stats_nodes_count_data_frozen":           0,
					"cluster_stats_nodes_count_data_hot":              2,
					"cluster_stats_nodes_count_data_warm":             0,
					"cluster_stats_nodes_count_ingest":                2,
					"cluster_stats_nodes_count_master":                3,
					"cluster_stats_nodes_count_ml":                    0,
					"cluster_stats_nodes_count_remote_cluster_client": 2,
					"cluster_stats_nodes_count_voting_only":           1,
				},
			},
		},
		"8.4.2 only indices_stats": {
			indices: true,
			want: map[string]map[string]float64{
				"my-index-000001": {
					"index_docs_count":          1,
					"index_health_green":        0,
					"index_health_red":          0,
					"index_health_yellow":       1,
					"index_shards_count":        2,
					"index_store_size_in_bytes": 208,
				},
				"my-index-000002": {
					"index_docs_count":          1,
					"index_health_green":        0,
					"index_health_red":          0,
					"index_health_yellow":       1,
					"index_shards_count":        2,
					"index_store_size_in_bytes": 208,
				},
				"my-index-000003": {
					"index_docs_count":          1,
					"index_health_green":        0,
					"index_health_red":          0,
					"index_health_yellow":       1,
					"index_shards_count":        2,
					"index_store_size_in_bytes": 208,
				},
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.ClusterMode = tt.clusterMode
			c.CollectNodeStats = tt.nodes
			c.CollectClusterHealth = tt.health
			c.CollectClusterStats = tt.stats
			c.CollectIndicesStats = tt.indices
			testServer(t, c, serveStats)
			engine := collecttest.NewChartEngine(t, c)
			for range 2 {
				collecttest.CollectPlan(t, c, engine)
				got := make(map[string]map[string]float64)
				c.MetricStore().
					Read(metrix.ReadFlatten()).
					ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
						id, ok := labels.Get("node_id")
						if !ok {
							id, ok = labels.Get("index")
							if !ok {
								id = "cluster"
							}
						}
						if got[id] == nil {
							got[id] = make(map[string]float64)
						}
						got[id][name] = value
					})
				assert.Equal(t, tt.want, got)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// testServer points c at a server with the handler and initializes c.
func testServer(t *testing.T, c *Collector, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
}

// serveStats answers every endpoint with the 8.4.2 test data.
func serveStats(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case urlPathNodesStats:
		_, _ = w.Write(dataVer842NodesStats)
	case urlPathLocalNodeStats:
		_, _ = w.Write(dataVer842NodesLocalStats)
	case urlPathClusterHealth:
		_, _ = w.Write(dataVer842ClusterHealth)
	case urlPathClusterStats:
		_, _ = w.Write(dataVer842ClusterStats)
	case urlPathIndicesStats:
		_, _ = w.Write(dataVer842CatIndicesStats)
	case "/":
		_, _ = w.Write(dataVer842Info)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}
