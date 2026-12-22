// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	activeProcesses    metrix.SnapshotGauge
	maxActiveProcesses metrix.SnapshotGauge
	idleProcesses      metrix.SnapshotGauge

	requests           metrix.SnapshotCounter
	maxChildrenReached metrix.SnapshotCounter
	slowRequests       metrix.SnapshotCounter

	requestDuration metrix.SnapshotMeasureSetGauge
	requestCPU      metrix.SnapshotMeasureSetGauge
	requestMemory   metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	fields := metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "min"},
		metrix.MeasureFieldSpec{Name: "max"},
		metrix.MeasureFieldSpec{Name: "avg"},
	)
	return collectorMetrics{
		activeProcesses:    meter.Gauge("active_processes"),
		maxActiveProcesses: meter.Gauge("max_active_processes"),
		idleProcesses:      meter.Gauge("idle_processes"),

		requests:           meter.Counter("requests_total"),
		maxChildrenReached: meter.Counter("max_children_reached_total"),
		slowRequests:       meter.Counter("slow_requests_total"),

		requestDuration: meter.MeasureSetGauge("request_duration_microseconds", fields),
		requestCPU:      meter.MeasureSetGauge("request_cpu_percent", fields),
		requestMemory:   meter.MeasureSetGauge("request_memory_bytes", fields),
	}
}
