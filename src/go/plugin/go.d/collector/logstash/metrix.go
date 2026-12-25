// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	threads         metrix.SnapshotGauge
	heapUsedPercent metrix.SnapshotGauge
	heap            memoryMetrics
	eden            memoryMetrics
	survivor        memoryMetrics
	old             memoryMetrics
	edenGC          gcMetrics
	oldGC           gcMetrics
	openFDs         metrix.SnapshotGauge
	uptime          metrix.SnapshotGauge

	events         eventMetrics
	pipelineEvents eventMetrics
}

type memoryMetrics struct {
	committed metrix.SnapshotGauge
	used      metrix.SnapshotGauge
}

type gcMetrics struct {
	count metrix.SnapshotCounter
	time  metrix.SnapshotCounter
}

type eventMetrics struct {
	in                metrix.SnapshotCounter
	filtered          metrix.SnapshotCounter
	out               metrix.SnapshotCounter
	duration          metrix.SnapshotCounter
	queuePushDuration metrix.SnapshotCounter
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	memory := func(prefix string) memoryMetrics {
		return memoryMetrics{
			committed: meter.Gauge(prefix + "_committed_bytes"),
			used:      meter.Gauge(prefix + "_used_bytes"),
		}
	}
	gc := func(prefix string) gcMetrics {
		return gcMetrics{
			count: meter.Counter(prefix + "_collections_total"),
			time:  meter.Counter(prefix + "_collection_milliseconds_total"),
		}
	}
	events := func(prefix string) eventMetrics {
		return eventMetrics{
			in:                meter.Counter(prefix + "_in_total"),
			filtered:          meter.Counter(prefix + "_filtered_total"),
			out:               meter.Counter(prefix + "_out_total"),
			duration:          meter.Counter(prefix + "_duration_milliseconds_total"),
			queuePushDuration: meter.Counter(prefix + "_queue_push_duration_milliseconds_total"),
		}
	}

	return collectorMetrics{
		meter:           meter,
		threads:         meter.Gauge("jvm_threads"),
		heapUsedPercent: meter.Gauge("jvm_heap_used_percent"),
		heap:            memory("jvm_heap"),
		eden:            memory("jvm_eden"),
		survivor:        memory("jvm_survivor"),
		old:             memory("jvm_old"),
		edenGC:          gc("jvm_gc_eden"),
		oldGC:           gc("jvm_gc_old"),
		openFDs:         meter.Gauge("open_file_descriptors"),
		uptime:          meter.Gauge("jvm_uptime_milliseconds"),
		events:          events("events"),
		pipelineEvents:  events("pipeline_events"),
	}
}
