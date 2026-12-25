// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

// https://www.elastic.co/docs/api/logstash/operation/operation-nodestats
type nodeStats struct {
	JVM       jvmStats                 `json:"jvm"`
	Process   processStats             `json:"process"`
	Events    eventsStats              `json:"events"`
	Pipelines map[string]pipelineStats `json:"pipelines"`
}

type pipelineStats struct {
	Events eventsStats `json:"events"`
}

type eventsStats struct {
	In                        int64 `json:"in"`
	Filtered                  int64 `json:"filtered"`
	Out                       int64 `json:"out"`
	DurationInMillis          int64 `json:"duration_in_millis"`
	QueuePushDurationInMillis int64 `json:"queue_push_duration_in_millis"`
}

type processStats struct {
	OpenFileDescriptors int64 `json:"open_file_descriptors"`
}

type jvmStats struct {
	Threads struct {
		Count int64 `json:"count"`
	} `json:"threads"`
	Mem            jvmMemStats `json:"mem"`
	GC             jvmGCStats  `json:"gc"`
	UptimeInMillis int64       `json:"uptime_in_millis"`
}

type jvmMemStats struct {
	HeapUsedPercent      int64 `json:"heap_used_percent"`
	HeapCommittedInBytes int64 `json:"heap_committed_in_bytes"`
	HeapUsedInBytes      int64 `json:"heap_used_in_bytes"`
	Pools                struct {
		Survivor jvmPoolStats `json:"survivor"`
		Old      jvmPoolStats `json:"old"`
		Young    jvmPoolStats `json:"young"`
	} `json:"pools"`
}

type jvmPoolStats struct {
	UsedInBytes      int64 `json:"used_in_bytes"`
	CommittedInBytes int64 `json:"committed_in_bytes"`
}

type jvmGCStats struct {
	Collectors struct {
		Old   gcCollectorStats `json:"old"`
		Young gcCollectorStats `json:"young"`
	} `json:"collectors"`
}

type gcCollectorStats struct {
	CollectionTimeInMillis int64 `json:"collection_time_in_millis"`
	CollectionCount        int64 `json:"collection_count"`
}
