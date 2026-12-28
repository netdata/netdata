// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (m *collectorMetrics) write(stats *nodeStats) {
	m.writeJVM(&stats.JVM)
	m.openFileDescriptors.Observe(float64(stats.Process.OpenFileDescriptors))

	m.nodeEvents.write(stats.Events)
	for id, pipeline := range stats.Pipelines {
		m.pipelineEvents.write(pipeline.Events, m.meter.LabelSet(metrix.Label{Key: "pipeline", Value: id}))
	}
}

func (m *collectorMetrics) writeJVM(jvm *jvmStats) {
	m.threads.Observe(float64(jvm.Threads.Count))
	m.uptime.Observe(float64(jvm.UptimeInMillis))

	mem := &jvm.Mem
	m.heapUsedPercent.Observe(float64(mem.HeapUsedPercent))
	m.heap.write(mem.HeapCommittedInBytes, mem.HeapUsedInBytes)

	// Logstash reports the Eden space, and the garbage collector that empties it, as "young".
	m.edenPool.write(mem.Pools.Young.CommittedInBytes, mem.Pools.Young.UsedInBytes)
	m.survivorPool.write(mem.Pools.Survivor.CommittedInBytes, mem.Pools.Survivor.UsedInBytes)
	m.oldPool.write(mem.Pools.Old.CommittedInBytes, mem.Pools.Old.UsedInBytes)

	m.edenGC.write(jvm.GC.Collectors.Young)
	m.oldGC.write(jvm.GC.Collectors.Old)
}

func (m *memoryMetrics) write(committed, used int64) {
	m.committed.Observe(float64(committed))
	m.used.Observe(float64(used))
}

func (m *gcMetrics) write(gc gcCollectorStats) {
	m.collections.ObserveTotal(float64(gc.CollectionCount))
	m.duration.ObserveTotal(float64(gc.CollectionTimeInMillis))
}

func (m *eventMetrics) write(events eventStats, labels ...metrix.LabelSet) {
	m.in.ObserveTotal(float64(events.In), labels...)
	m.filtered.ObserveTotal(float64(events.Filtered), labels...)
	m.out.ObserveTotal(float64(events.Out), labels...)
	m.duration.ObserveTotal(float64(events.DurationInMillis), labels...)
	m.queuePushDuration.ObserveTotal(float64(events.QueuePushDurationInMillis), labels...)
}
