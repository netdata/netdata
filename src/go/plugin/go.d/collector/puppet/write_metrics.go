// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import "math"

// cpuUsagePrecision keeps three decimals of a CPU percentage in a whole number. The CPU chart divides by it.
const cpuUsagePrecision = 1000

func (m *metrics) write(jvm *jvmMetrics) {
	m.heap.write(jvm.HeapMemory)
	m.nonHeap.write(jvm.NonHeapMemory)

	m.cpuUsage.Observe(math.Trunc(jvm.CPUUsage * cpuUsagePrecision))
	m.gcCPUUsage.Observe(math.Trunc(jvm.GCCPUUsage * cpuUsagePrecision))

	m.fdUsed.Observe(float64(jvm.FileDescriptors.Used))
	m.fdMax.Observe(float64(jvm.FileDescriptors.Max))
}

func (m *memoryMetrics) write(usage memoryUsage) {
	m.committed.Observe(float64(usage.Committed))
	m.used.Observe(float64(usage.Used))
	m.max.Observe(float64(usage.Max))
	m.init.Observe(float64(usage.Init))
}
