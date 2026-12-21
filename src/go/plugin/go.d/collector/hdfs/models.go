// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import "encoding/json"

// nodeRole is the HDFS daemon behind the JMX endpoint, as its JvmMetrics bean names it in tag.ProcessName.
type nodeRole string

const (
	roleNameNode nodeRole = "NameNode"
	roleDataNode nodeRole = "DataNode"
)

// jmxBeans holds the raw JSON of the first bean of each kind in a JMX response; nil when the response has none.
type jmxBeans struct {
	jvm              json.RawMessage
	rpcActivity      json.RawMessage
	fsNamesystem     json.RawMessage
	fsDatasetState   json.RawMessage
	dataNodeActivity json.RawMessage
}

// jmxSample holds the decoded beans of one scrape. A missing or malformed bean leaves its group nil.
type jmxSample struct {
	jvm              *jvmBean
	rpcActivity      *rpcActivityBean
	fsNamesystem     *fsNamesystemBean
	fsDatasetState   *fsDatasetStateBean
	dataNodeActivity *dataNodeActivityBean
}

type jvmBean struct {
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

type rpcActivityBean struct {
	ReceivedBytes            float64
	SentBytes                float64
	RpcQueueTimeNumOps       float64
	RpcQueueTimeAvgTime      float64
	RpcProcessingTimeAvgTime float64
	NumOpenConnections       float64
	CallQueueLength          float64
}

type fsNamesystemBean struct {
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

type fsDatasetStateBean struct {
	Capacity         float64
	DfsUsed          float64
	Remaining        float64
	NumFailedVolumes float64
}

type dataNodeActivityBean struct {
	BytesWritten float64
	BytesRead    float64
}
