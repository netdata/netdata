// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	threads         metrix.SnapshotGauge
	heapUsedPercent metrix.SnapshotGauge
	heap            memoryMetrics
	edenPool        memoryMetrics
	survivorPool    memoryMetrics
	oldPool         memoryMetrics
	edenGC          gcMetrics
	oldGC           gcMetrics
	uptime          metrix.SnapshotGauge

	openFileDescriptors metrix.SnapshotGauge

	nodeEvents     eventMetrics
	pipelineEvents eventMetrics // with the pipeline label
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:               meter,
		threads:             meter.Gauge("jvm_threads"),
		heapUsedPercent:     meter.Gauge("jvm_heap_used_percent"),
		heap:                newMemoryMetrics(meter, "jvm_heap"),
		edenPool:            newMemoryMetrics(meter, "jvm_pool_eden"),
		survivorPool:        newMemoryMetrics(meter, "jvm_pool_survivor"),
		oldPool:             newMemoryMetrics(meter, "jvm_pool_old"),
		edenGC:              newGCMetrics(meter, "jvm_gc_eden"),
		oldGC:               newGCMetrics(meter, "jvm_gc_old"),
		uptime:              meter.Gauge("jvm_uptime_milliseconds"),
		openFileDescriptors: meter.Gauge("open_file_descriptors"),
		nodeEvents:          newEventMetrics(meter, "events"),
		pipelineEvents:      newEventMetrics(meter, "pipeline_events"),
	}
}

type memoryMetrics struct {
	committed metrix.SnapshotGauge
	used      metrix.SnapshotGauge
}

func newMemoryMetrics(meter metrix.SnapshotMeter, name string) memoryMetrics {
	return memoryMetrics{
		committed: meter.Gauge(name + "_committed_bytes"),
		used:      meter.Gauge(name + "_used_bytes"),
	}
}

type gcMetrics struct {
	collections metrix.SnapshotCounter
	duration    metrix.SnapshotCounter
}

func newGCMetrics(meter metrix.SnapshotMeter, name string) gcMetrics {
	return gcMetrics{
		collections: meter.Counter(name + "_collections_total"),
		duration:    meter.Counter(name + "_duration_milliseconds_total"),
	}
}

type eventMetrics struct {
	in                metrix.SnapshotCounter
	filtered          metrix.SnapshotCounter
	out               metrix.SnapshotCounter
	duration          metrix.SnapshotCounter
	queuePushDuration metrix.SnapshotCounter
}

func newEventMetrics(meter metrix.SnapshotMeter, name string) eventMetrics {
	return eventMetrics{
		in:                meter.Counter(name + "_in_total"),
		filtered:          meter.Counter(name + "_filtered_total"),
		out:               meter.Counter(name + "_out_total"),
		duration:          meter.Counter(name + "_duration_milliseconds_total"),
		queuePushDuration: meter.Counter(name + "_queue_push_duration_milliseconds_total"),
	}
}
