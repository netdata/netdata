// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	heap       memoryGauges
	nonHeap    memoryGauges
	cpuUsage   metrix.SnapshotGauge
	gcCPUUsage metrix.SnapshotGauge
	fdUsed     metrix.SnapshotGauge
	fdMax      metrix.SnapshotGauge
}

type memoryGauges struct {
	committed metrix.SnapshotGauge
	used      metrix.SnapshotGauge
	max       metrix.SnapshotGauge
	init      metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	memory := func(prefix string) memoryGauges {
		return memoryGauges{
			committed: meter.Gauge(prefix + "_committed"),
			used:      meter.Gauge(prefix + "_used"),
			max:       meter.Gauge(prefix + "_max"),
			init:      meter.Gauge(prefix + "_init"),
		}
	}
	return collectorMetrics{
		heap:       memory("jvm_heap"),
		nonHeap:    memory("jvm_nonheap"),
		cpuUsage:   meter.Gauge("cpu_usage"),
		gcCPUUsage: meter.Gauge("gc_cpu_usage"),
		fdUsed:     meter.Gauge("fd_used"),
		fdMax:      meter.Gauge("fd_max"),
	}
}

func (m *collectorMetrics) observe(jvm *jvmMetrics) {
	m.heap.observe(jvm.HeapMemory)
	m.nonHeap.observe(jvm.NonHeapMemory)

	// The CPU chart expects integer thousandths of a percent.
	m.cpuUsage.Observe(math.Trunc(jvm.CPUUsage * 1000))
	m.gcCPUUsage.Observe(math.Trunc(jvm.GCCPUUsage * 1000))

	m.fdUsed.Observe(float64(jvm.FileDescriptors.Used))
	m.fdMax.Observe(float64(jvm.FileDescriptors.Max))
}

func (m *memoryGauges) observe(usage memoryUsage) {
	m.committed.Observe(float64(usage.Committed))
	m.used.Observe(float64(usage.Used))
	m.max.Observe(float64(usage.Max))
	m.init.Observe(float64(usage.Init))
}
