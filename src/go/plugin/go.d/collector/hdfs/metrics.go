// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

// A missing or malformed bean leaves its group absent for this scrape.
type sample struct {
	jvm      *jvmMetrics
	rpc      *rpcActivityMetrics
	fs       *fsNameSystemMetrics
	dataset  *fsDatasetStateMetrics
	activity *dataNodeActivityMetrics
}

type jvmMetrics struct {
	MemHeapUsedM               float64
	MemHeapCommittedM          float64
	MemHeapMaxM                float64
	GcCount                    float64
	GcTimeMillis               float64
	GcNumWarnThresholdExceeded float64
	GcNumInfoThresholdExceeded float64
	ThreadsNew                 float64
	ThreadsRunnable            float64
	ThreadsBlocked             float64
	ThreadsWaiting             float64
	ThreadsTimedWaiting        float64
	ThreadsTerminated          float64
	LogFatal                   float64
	LogError                   float64
	LogWarn                    float64
	LogInfo                    float64
}

type rpcActivityMetrics struct {
	ReceivedBytes            float64
	SentBytes                float64
	RpcQueueTimeNumOps       float64
	RpcQueueTimeAvgTime      float64
	RpcProcessingTimeAvgTime float64
	NumOpenConnections       float64
	CallQueueLength          float64
}

type fsNameSystemMetrics struct {
	CapacityTotal         float64
	CapacityUsed          float64
	CapacityRemaining     float64
	CapacityUsedNonDFS    float64
	TotalLoad             float64
	BlocksTotal           float64
	FilesTotal            float64
	UnderReplicatedBlocks float64
	CorruptBlocks         float64
	MissingBlocks         float64
	NumLiveDataNodes      float64
	NumDeadDataNodes      float64
	VolumeFailuresTotal   float64
	StaleDataNodes        float64
}

type fsDatasetStateMetrics struct {
	Capacity         float64
	DfsUsed          float64
	Remaining        float64
	NumFailedVolumes float64
}

type dataNodeActivityMetrics struct {
	BytesWritten float64
	BytesRead    float64
}
