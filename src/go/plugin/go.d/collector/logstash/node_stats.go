// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

// nodeStats is the part of the node stats response that the charts need.
// https://www.elastic.co/docs/api/logstash/operation/operation-nodestats
type nodeStats struct {
	JVM       jvmStats                 `json:"jvm"`
	Process   processStats             `json:"process"`
	Events    eventStats               `json:"events"`
	Pipelines map[string]pipelineStats `json:"pipelines"`
}

type jvmStats struct {
	Threads struct {
		Count int64 `json:"count"`
	} `json:"threads"`
	Mem            jvmMemoryStats `json:"mem"`
	GC             jvmGCStats     `json:"gc"`
	UptimeInMillis int64          `json:"uptime_in_millis"`
}

type jvmMemoryStats struct {
	HeapUsedPercent      int64 `json:"heap_used_percent"`
	HeapCommittedInBytes int64 `json:"heap_committed_in_bytes"`
	HeapUsedInBytes      int64 `json:"heap_used_in_bytes"`
	Pools                struct {
		Young    memoryPoolStats `json:"young"`
		Survivor memoryPoolStats `json:"survivor"`
		Old      memoryPoolStats `json:"old"`
	} `json:"pools"`
}

type memoryPoolStats struct {
	CommittedInBytes int64 `json:"committed_in_bytes"`
	UsedInBytes      int64 `json:"used_in_bytes"`
}

type jvmGCStats struct {
	Collectors struct {
		Young gcCollectorStats `json:"young"`
		Old   gcCollectorStats `json:"old"`
	} `json:"collectors"`
}

type gcCollectorStats struct {
	CollectionCount        int64 `json:"collection_count"`
	CollectionTimeInMillis int64 `json:"collection_time_in_millis"`
}

type processStats struct {
	OpenFileDescriptors int64 `json:"open_file_descriptors"`
}

type pipelineStats struct {
	// Events is null while Logstash loads the pipeline, and for a pipeline that cannot start.
	Events eventStats `json:"events"`
}

// eventStats counts from the start of Logstash for the node, and from the last reload for a pipeline.
type eventStats struct {
	In                        int64 `json:"in"`
	Filtered                  int64 `json:"filtered"`
	Out                       int64 `json:"out"`
	DurationInMillis          int64 `json:"duration_in_millis"`
	QueuePushDurationInMillis int64 `json:"queue_push_duration_in_millis"`
}
