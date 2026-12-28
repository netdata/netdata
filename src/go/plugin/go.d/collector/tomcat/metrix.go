// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	requests       metrix.SnapshotCounter
	bytesReceived  metrix.SnapshotCounter
	bytesSent      metrix.SnapshotCounter
	processingTime metrix.SnapshotCounter
	errors         metrix.SnapshotCounter
	threadsIdle    metrix.SnapshotGauge
	threadsBusy    metrix.SnapshotGauge

	memoryFree metrix.SnapshotGauge
	memoryUsed metrix.SnapshotGauge

	poolCommitted metrix.SnapshotGauge
	poolUsed      metrix.SnapshotGauge
	poolMax       metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:          meter,
		requests:       meter.Counter("connector_requests"),
		bytesReceived:  meter.Counter("connector_bytes_received"),
		bytesSent:      meter.Counter("connector_bytes_sent"),
		processingTime: meter.Counter("connector_processing_time"),
		errors:         meter.Counter("connector_errors"),
		threadsIdle:    meter.Gauge("connector_threads_idle"),
		threadsBusy:    meter.Gauge("connector_threads_busy"),
		memoryFree:     meter.Gauge("jvm_memory_free"),
		memoryUsed:     meter.Gauge("jvm_memory_used"),
		poolCommitted:  meter.Gauge("jvm_memory_pool_committed"),
		poolUsed:       meter.Gauge("jvm_memory_pool_used"),
		poolMax:        meter.Gauge("jvm_memory_pool_max"),
	}
}
