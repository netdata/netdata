// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// cpuUsagePrecision keeps three decimals of a CPU percentage in a whole number. The CPU chart divides by it.
const cpuUsagePrecision = 1000

func (m *metrics) write(jvm *jvmMetrics) {
	m.heap.write(jvm.HeapMemory)
	m.nonHeap.write(jvm.NonHeapMemory)

	writeCPUUsage(m.cpuUsage, jvm.CPUUsage)
	writeCPUUsage(m.gcCPUUsage, jvm.GCCPUUsage)

	m.fdUsed.Observe(float64(jvm.FileDescriptors.Used))
	m.fdMax.Observe(float64(jvm.FileDescriptors.Max))
}

// writeCPUUsage leaves a gap for a negative percent: Puppet Server has not measured its CPU usage.
func writeCPUUsage(gauge metrix.SnapshotGauge, percent float64) {
	if percent < 0 {
		return
	}
	gauge.Observe(math.Trunc(percent * cpuUsagePrecision))
}

func (m *memoryMetrics) write(usage memoryUsage) {
	m.committed.Observe(float64(usage.Committed))
	m.used.Observe(float64(usage.Used))
	m.max.Observe(float64(usage.Max))
	m.init.Observe(float64(usage.Init))
}
