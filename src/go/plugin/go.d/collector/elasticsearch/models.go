// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

// esStats holds the responses of one poll. A nil or empty field is an endpoint that is disabled, failed or returned
// nothing.
type esStats struct {
	// https://www.elastic.co/guide/en/elasticsearch/reference/current/cluster-nodes-stats.html
	nodes map[string]*esNodeStats
	// https://www.elastic.co/guide/en/elasticsearch/reference/current/cluster-health.html
	clusterHealth *esClusterHealth
	// https://www.elastic.co/guide/en/elasticsearch/reference/current/cluster-stats.html
	clusterStats *esClusterStats
	// https://www.elastic.co/guide/en/elasticsearch/reference/current/cat-indices.html
	indices []esIndexStats
}

func (s *esStats) empty() bool {
	return len(s.nodes) == 0 && s.clusterHealth == nil && s.clusterStats == nil && len(s.indices) == 0
}

type (
	esNodesStats struct {
		Nodes map[string]*esNodeStats `json:"nodes"`
	}
	esNodeStats struct {
		Name    string
		Host    string
		Indices struct {
			Indexing struct {
				IndexTotal        float64 `json:"index_total"`
				IndexCurrent      float64 `json:"index_current"`
				IndexTimeInMillis float64 `json:"index_time_in_millis"`
			}
			Search struct {
				FetchTotal        float64 `json:"fetch_total"`
				FetchCurrent      float64 `json:"fetch_current"`
				FetchTimeInMillis float64 `json:"fetch_time_in_millis"`
				QueryTotal        float64 `json:"query_total"`
				QueryCurrent      float64 `json:"query_current"`
				QueryTimeInMillis float64 `json:"query_time_in_millis"`
			}
			Refresh struct {
				Total        float64
				TimeInMillis float64 `json:"total_time_in_millis"`
			}
			Flush struct {
				Total        float64
				TimeInMillis float64 `json:"total_time_in_millis"`
			}
			FieldData struct {
				MemorySizeInBytes float64 `json:"memory_size_in_bytes"`
				Evictions         float64
			}
			Segments struct {
				Count                     float64 `json:"count"`
				MemoryInBytes             float64 `json:"memory_in_bytes"`
				TermsMemoryInBytes        float64 `json:"terms_memory_in_bytes"`
				StoredFieldsMemoryInBytes float64 `json:"stored_fields_memory_in_bytes"`
				TermVectorsMemoryInBytes  float64 `json:"term_vectors_memory_in_bytes"`
				NormsMemoryInBytes        float64 `json:"norms_memory_in_bytes"`
				PointsMemoryInBytes       float64 `json:"points_memory_in_bytes"`
				DocValuesMemoryInBytes    float64 `json:"doc_values_memory_in_bytes"`
				IndexWriterMemoryInBytes  float64 `json:"index_writer_memory_in_bytes"`
				VersionMapMemoryInBytes   float64 `json:"version_map_memory_in_bytes"`
				FixedBitSetMemoryInBytes  float64 `json:"fixed_bit_set_memory_in_bytes"`
			}
			Translog struct {
				Operations             float64
				SizeInBytes            float64 `json:"size_in_bytes"`
				UncommittedOperations  float64 `json:"uncommitted_operations"`
				UncommittedSizeInBytes float64 `json:"uncommitted_size_in_bytes"`
			}
		}
		Process struct {
			OpenFileDescriptors float64 `json:"open_file_descriptors"`
		}
		JVM struct {
			Mem struct {
				HeapUsedPercent      float64 `json:"heap_used_percent"`
				HeapUsedInBytes      float64 `json:"heap_used_in_bytes"`
				HeapCommittedInBytes float64 `json:"heap_committed_in_bytes"`
			}
			GC struct {
				Collectors struct {
					Young struct {
						CollectionCount        float64 `json:"collection_count"`
						CollectionTimeInMillis float64 `json:"collection_time_in_millis"`
					}
					Old struct {
						CollectionCount        float64 `json:"collection_count"`
						CollectionTimeInMillis float64 `json:"collection_time_in_millis"`
					}
				}
			}
			BufferPools struct {
				Mapped struct {
					Count                float64
					UsedInBytes          float64 `json:"used_in_bytes"`
					TotalCapacityInBytes float64 `json:"total_capacity_in_bytes"`
				}
				Direct struct {
					Count                float64
					UsedInBytes          float64 `json:"used_in_bytes"`
					TotalCapacityInBytes float64 `json:"total_capacity_in_bytes"`
				}
			} `json:"buffer_pools"`
		}
		// https://www.elastic.co/guide/en/elasticsearch/reference/current/modules-threadpool.html
		ThreadPool struct {
			Generic struct {
				Queue    float64
				Rejected float64
			}
			Search struct {
				Queue    float64
				Rejected float64
			}
			SearchThrottled struct {
				Queue    float64
				Rejected float64
			} `json:"search_throttled"`
			Get struct {
				Queue    float64
				Rejected float64
			}
			Analyze struct {
				Queue    float64
				Rejected float64
			}
			Write struct {
				Queue    float64
				Rejected float64
			}
			Snapshot struct {
				Queue    float64
				Rejected float64
			}
			Warmer struct {
				Queue    float64
				Rejected float64
			}
			Refresh struct {
				Queue    float64
				Rejected float64
			}
			Listener struct {
				Queue    float64
				Rejected float64
			}
			FetchShardStarted struct {
				Queue    float64
				Rejected float64
			} `json:"fetch_shard_started"`
			FetchShardStore struct {
				Queue    float64
				Rejected float64
			} `json:"fetch_shard_store"`
			Flush struct {
				Queue    float64
				Rejected float64
			}
			ForceMerge struct {
				Queue    float64
				Rejected float64
			} `json:"force_merge"`
			Management struct {
				Queue    float64
				Rejected float64
			}
		} `json:"thread_pool"`
		Transport struct {
			RxCount       float64 `json:"rx_count"`
			RxSizeInBytes float64 `json:"rx_size_in_bytes"`
			TxCount       float64 `json:"tx_count"`
			TxSizeInBytes float64 `json:"tx_size_in_bytes"`
		}
		HTTP struct {
			CurrentOpen float64 `json:"current_open"`
		}
		Breakers struct {
			Request struct {
				Tripped float64
			}
			FieldData struct {
				Tripped float64
			}
			// Elasticsearch names this breaker "inflight_requests", OpenSearch "in_flight_requests".
			InFlightRequests struct {
				Tripped float64
			} `json:"inflight_requests"`
			InFlightRequestsOpenSearch struct {
				Tripped float64
			} `json:"in_flight_requests"`
			ModelInference struct {
				Tripped float64
			} `json:"model_inference"`
			Accounting struct {
				Tripped float64
			}
			Parent struct {
				Tripped float64
			}
		}
	}
)

type esClusterHealth struct {
	Status                  string
	NumOfNodes              float64 `json:"number_of_nodes"`
	NumOfDataNodes          float64 `json:"number_of_data_nodes"`
	ActivePrimaryShards     float64 `json:"active_primary_shards"`
	ActiveShards            float64 `json:"active_shards"`
	RelocatingShards        float64 `json:"relocating_shards"`
	InitializingShards      float64 `json:"initializing_shards"`
	UnassignedShards        float64 `json:"unassigned_shards"`
	DelayedUnassignedShards float64 `json:"delayed_unassigned_shards"`
	NumOfPendingTasks       float64 `json:"number_of_pending_tasks"`
	NumOfInFlightFetch      float64 `json:"number_of_in_flight_fetch"`
}

type esClusterStats struct {
	Nodes struct {
		Count struct {
			CoordinatingOnly    float64 `json:"coordinating_only"`
			Data                float64
			DataCold            float64 `json:"data_cold"`
			DataContent         float64 `json:"data_content"`
			DataFrozen          float64 `json:"data_frozen"`
			DataHot             float64 `json:"data_hot"`
			DataWarm            float64 `json:"data_warm"`
			Ingest              float64
			Master              float64
			ML                  float64
			RemoteClusterClient float64 `json:"remote_cluster_client"`
			VotingOnly          float64 `json:"voting_only"`
		}
	}
	Indices struct {
		Count  float64
		Shards struct {
			Total       float64
			Primaries   float64
			Replication float64
		}
		Docs struct {
			Count float64
		}
		Store struct {
			SizeInBytes float64 `json:"size_in_bytes"`
		}
		QueryCache struct {
			HitCount  float64 `json:"hit_count"`
			MissCount float64 `json:"miss_count"`
		} `json:"query_cache"`
	}
}

type esIndexStats struct {
	Index     string
	Health    string
	Pri       string
	Rep       string
	DocsCount string `json:"docs.count"`
	StoreSize string `json:"store.size"`
}
