// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"errors"
	"math"
)

// write observes every bean group present in the sample. An error aborts the cycle, discarding what was observed.
func (m *metrics) write(s jmxSample) error {
	if s.jvm != nil {
		if err := m.jvm.write(s.jvm); err != nil {
			return err
		}
	}
	if s.rpcActivity != nil {
		if err := m.rpcActivity.write(s.rpcActivity); err != nil {
			return err
		}
	}
	if s.fsNamesystem != nil {
		if err := m.fsNamesystem.write(s.fsNamesystem); err != nil {
			return err
		}
	}
	if s.fsDatasetState != nil {
		if err := m.fsDatasetState.write(s.fsDatasetState); err != nil {
			return err
		}
	}
	if s.dataNodeActivity != nil {
		m.dataNodeActivity.write(s.dataNodeActivity)
	}
	return nil
}

func (m *jvmMetrics) write(b *jvmBean) error {
	// Heap dimensions use thousandths of MiB. The chart variable uses whole MiB.
	committed, used := b.MemHeapCommittedM*1000, b.MemHeapUsedM*1000
	if math.IsInf(committed, 0) || math.IsInf(used, 0) {
		return errors.New("JMX heap size overflows after scaling")
	}
	m.heapCommitted.Observe(committed)
	m.heapUsed.Observe(used)
	m.heapMax.Observe(math.Trunc(b.MemHeapMaxM))
	m.gcCount.ObserveTotal(b.GcCount)
	m.gcTime.ObserveTotal(b.GcTimeMillis)
	m.gcInfo.ObserveTotal(b.GcNumInfoThresholdExceeded)
	m.gcWarn.ObserveTotal(b.GcNumWarnThresholdExceeded)
	m.threadsNew.Observe(b.ThreadsNew)
	m.threadsRunnable.Observe(b.ThreadsRunnable)
	m.threadsBlocked.Observe(b.ThreadsBlocked)
	m.threadsWaiting.Observe(b.ThreadsWaiting)
	m.threadsTimedWaiting.Observe(b.ThreadsTimedWaiting)
	m.threadsTerminated.Observe(b.ThreadsTerminated)
	m.logInfo.ObserveTotal(b.LogInfo)
	m.logError.ObserveTotal(b.LogError)
	m.logWarn.ObserveTotal(b.LogWarn)
	m.logFatal.ObserveTotal(b.LogFatal)
	return nil
}

func (m *rpcActivityMetrics) write(b *rpcActivityBean) error {
	// Average times use thousandths of a millisecond.
	queueTime, processingTime := b.RpcQueueTimeAvgTime*1000, b.RpcProcessingTimeAvgTime*1000
	if math.IsInf(queueTime, 0) || math.IsInf(processingTime, 0) {
		return errors.New("JMX RPC time overflows after scaling")
	}
	m.received.ObserveTotal(b.ReceivedBytes)
	m.sent.ObserveTotal(b.SentBytes)
	m.calls.ObserveTotal(b.RpcQueueTimeNumOps)
	m.openConns.Observe(b.NumOpenConnections)
	m.queueLength.Observe(b.CallQueueLength)
	m.queueTime.Observe(queueTime)
	m.processingTime.Observe(processingTime)
	return nil
}

func (m *fsNamesystemMetrics) write(b *fsNamesystemBean) error {
	// The NameNode's CapacityUsed counts DFS bytes only.
	used := b.CapacityUsed + b.CapacityUsedNonDFS
	if math.IsInf(used, 0) {
		return errors.New("JMX NameNode used capacity overflows")
	}
	m.capacity.total.Observe(b.CapacityTotal)
	m.capacity.remaining.Observe(b.CapacityRemaining)
	m.capacity.used.Observe(used)
	m.capacity.dfs.Observe(b.CapacityUsed)
	m.capacity.nonDFS.Observe(b.CapacityUsedNonDFS)
	m.load.Observe(b.TotalLoad)
	m.volumeFailures.ObserveTotal(b.VolumeFailuresTotal)
	m.files.Observe(b.FilesTotal)
	m.blocks.Observe(b.BlocksTotal)
	m.corruptBlocks.Observe(b.CorruptBlocks)
	m.missingBlocks.Observe(b.MissingBlocks)
	m.underReplicatedBlocks.Observe(b.UnderReplicatedBlocks)
	m.liveNodes.Observe(b.NumLiveDataNodes)
	m.deadNodes.Observe(b.NumDeadDataNodes)
	m.staleNodes.Observe(b.StaleDataNodes)
	return nil
}

func (m *fsDatasetStateMetrics) write(b *fsDatasetStateBean) error {
	// A DataNode reports its DFS bytes; the rest of its used capacity is non-DFS data.
	used := b.Capacity - b.Remaining
	nonDFS := used - b.DfsUsed
	if math.IsInf(nonDFS, 0) {
		return errors.New("JMX DataNode used capacity overflows")
	}
	m.capacity.total.Observe(b.Capacity)
	m.capacity.remaining.Observe(b.Remaining)
	m.capacity.used.Observe(used)
	m.capacity.dfs.Observe(b.DfsUsed)
	m.capacity.nonDFS.Observe(nonDFS)
	m.failedVolumes.Observe(b.NumFailedVolumes)
	return nil
}

func (m *dataNodeActivityMetrics) write(b *dataNodeActivityBean) {
	m.bytesRead.ObserveTotal(b.BytesRead)
	m.bytesWritten.ObserveTotal(b.BytesWritten)
}
