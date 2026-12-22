// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	heap       memoryMetrics
	nonHeap    memoryMetrics
	cpuUsage   metrix.SnapshotGauge
	gcCPUUsage metrix.SnapshotGauge
	fdUsed     metrix.SnapshotGauge
	fdMax      metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		heap:       newMemoryMetrics(meter, "jvm_heap"),
		nonHeap:    newMemoryMetrics(meter, "jvm_nonheap"),
		cpuUsage:   meter.Gauge("cpu_usage"),
		gcCPUUsage: meter.Gauge("gc_cpu_usage"),
		fdUsed:     meter.Gauge("fd_used"),
		fdMax:      meter.Gauge("fd_max"),
	}
}

type memoryMetrics struct {
	committed metrix.SnapshotGauge
	used      metrix.SnapshotGauge
	max       metrix.SnapshotGauge
	init      metrix.SnapshotGauge
}

func newMemoryMetrics(meter metrix.SnapshotMeter, name string) memoryMetrics {
	return memoryMetrics{
		committed: meter.Gauge(name + "_committed"),
		used:      meter.Gauge(name + "_used"),
		max:       meter.Gauge(name + "_max"),
		init:      meter.Gauge(name + "_init"),
	}
}
