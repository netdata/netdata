// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"errors"
	"math"
)

func (m *metrics) write(s sample) error {
	if v := s.jvm; v != nil {
		// Heap dimensions use thousandths of MiB. The chart variable uses whole MiB.
		committed, used := v.MemHeapCommittedM*1000, v.MemHeapUsedM*1000
		if math.IsInf(committed, 0) || math.IsInf(used, 0) {
			return errors.New("JMX heap size overflows after scaling")
		}
		m.heapCommitted.Observe(committed)
		m.heapUsed.Observe(used)
		m.heapMax.Observe(math.Trunc(v.MemHeapMaxM))
		m.gcCount.ObserveTotal(v.GcCount)
		m.gcTime.ObserveTotal(v.GcTimeMillis)
		m.gcInfo.ObserveTotal(v.GcNumInfoThresholdExceeded)
		m.gcWarn.ObserveTotal(v.GcNumWarnThresholdExceeded)
		m.threadsNew.Observe(v.ThreadsNew)
		m.threadsRunnable.Observe(v.ThreadsRunnable)
		m.threadsBlocked.Observe(v.ThreadsBlocked)
		m.threadsWaiting.Observe(v.ThreadsWaiting)
		m.threadsTimedWaiting.Observe(v.ThreadsTimedWaiting)
		m.threadsTerminated.Observe(v.ThreadsTerminated)
		m.logInfo.ObserveTotal(v.LogInfo)
		m.logError.ObserveTotal(v.LogError)
		m.logWarn.ObserveTotal(v.LogWarn)
		m.logFatal.ObserveTotal(v.LogFatal)
	}
	if v := s.rpc; v != nil {
		queue, processing := v.RpcQueueTimeAvgTime*1000, v.RpcProcessingTimeAvgTime*1000
		if math.IsInf(queue, 0) || math.IsInf(processing, 0) {
			return errors.New("JMX RPC time overflows after scaling")
		}
		m.rpcReceived.ObserveTotal(v.ReceivedBytes)
		m.rpcSent.ObserveTotal(v.SentBytes)
		m.rpcCalls.ObserveTotal(v.RpcQueueTimeNumOps)
		m.rpcOpen.Observe(v.NumOpenConnections)
		m.rpcQueueLength.Observe(v.CallQueueLength)
		m.rpcQueueTime.Observe(queue)
		m.rpcProcessingTime.Observe(processing)
	}
	if v := s.fs; v != nil {
		// NameNode CapacityUsed counts DFS bytes only.
		used := v.CapacityUsed + v.CapacityUsedNonDFS
		if math.IsInf(used, 0) {
			return errors.New("JMX NameNode used capacity overflows")
		}
		m.cluster.total.Observe(v.CapacityTotal)
		m.cluster.remaining.Observe(v.CapacityRemaining)
		m.cluster.used.Observe(used)
		m.cluster.dfs.Observe(v.CapacityUsed)
		m.cluster.nonDFS.Observe(v.CapacityUsedNonDFS)
		m.load.Observe(v.TotalLoad)
		m.volumeFailures.ObserveTotal(v.VolumeFailuresTotal)
		m.files.Observe(v.FilesTotal)
		m.blocks.Observe(v.BlocksTotal)
		m.corruptBlocks.Observe(v.CorruptBlocks)
		m.missingBlocks.Observe(v.MissingBlocks)
		m.underReplicatedBlocks.Observe(v.UnderReplicatedBlocks)
		m.liveNodes.Observe(v.NumLiveDataNodes)
		m.deadNodes.Observe(v.NumDeadDataNodes)
		m.staleNodes.Observe(v.StaleDataNodes)
	}
	if v := s.dataset; v != nil {
		used := v.Capacity - v.Remaining
		nonDFS := used - v.DfsUsed
		if math.IsInf(nonDFS, 0) {
			return errors.New("JMX DataNode used capacity overflows")
		}
		m.dataset.total.Observe(v.Capacity)
		m.dataset.remaining.Observe(v.Remaining)
		m.dataset.used.Observe(used)
		m.dataset.dfs.Observe(v.DfsUsed)
		m.dataset.nonDFS.Observe(nonDFS)
		m.failedVolumes.Observe(v.NumFailedVolumes)
	}
	if v := s.activity; v != nil {
		m.bytesRead.ObserveTotal(v.BytesRead)
		m.bytesWritten.ObserveTotal(v.BytesWritten)
	}
	return nil
}
