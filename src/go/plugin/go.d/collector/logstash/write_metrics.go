// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

func (m *collectorMetrics) observe(stats *nodeStats) {
	jvm := &stats.JVM
	m.threads.Observe(float64(jvm.Threads.Count))
	m.heapUsedPercent.Observe(float64(jvm.Mem.HeapUsedPercent))
	m.heap.observe(jvm.Mem.HeapCommittedInBytes, jvm.Mem.HeapUsedInBytes)

	// Logstash reports the pools and collectors charted as eden under "young".
	pools := &jvm.Mem.Pools
	m.eden.observe(pools.Young.CommittedInBytes, pools.Young.UsedInBytes)
	m.survivor.observe(pools.Survivor.CommittedInBytes, pools.Survivor.UsedInBytes)
	m.old.observe(pools.Old.CommittedInBytes, pools.Old.UsedInBytes)
	m.edenGC.observe(jvm.GC.Collectors.Young)
	m.oldGC.observe(jvm.GC.Collectors.Old)
	m.uptime.Observe(float64(jvm.UptimeInMillis))
	m.openFDs.Observe(float64(stats.Process.OpenFileDescriptors))

	m.events.observe(stats.Events)
	for id, pipeline := range stats.Pipelines {
		labels := m.meter.LabelSet(metrix.Label{Key: "pipeline", Value: id})
		m.pipelineEvents.observe(pipeline.Events, labels)
	}
}

func (m *memoryMetrics) observe(committed, used int64) {
	m.committed.Observe(float64(committed))
	m.used.Observe(float64(used))
}

func (m *gcMetrics) observe(gc gcCollectorStats) {
	m.count.ObserveTotal(float64(gc.CollectionCount))
	m.time.ObserveTotal(float64(gc.CollectionTimeInMillis))
}

func (m *eventMetrics) observe(events eventsStats, labels ...metrix.LabelSet) {
	m.in.ObserveTotal(float64(events.In), labels...)
	m.filtered.ObserveTotal(float64(events.Filtered), labels...)
	m.out.ObserveTotal(float64(events.Out), labels...)
	m.duration.ObserveTotal(float64(events.DurationInMillis), labels...)
	m.queuePushDuration.ObserveTotal(float64(events.QueuePushDurationInMillis), labels...)
}
