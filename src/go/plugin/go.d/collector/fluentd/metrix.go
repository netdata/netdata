// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type pluginMetrics struct {
	retryCount            metrix.SnapshotGauge
	bufferQueueLength     metrix.SnapshotGauge
	bufferTotalQueuedSize metrix.SnapshotGauge
}

func newPluginMetrics(store metrix.CollectorStore, id string) *pluginMetrics {
	meter := store.Write().SnapshotMeter("").WithLabels(metrix.Label{Key: "plugin_id", Value: id})
	return &pluginMetrics{
		retryCount:            meter.Gauge("retry_count"),
		bufferQueueLength:     meter.Gauge("buffer_queue_length"),
		bufferTotalQueuedSize: meter.Gauge("buffer_total_queued_size"),
	}
}

func (m *pluginMetrics) observe(p pluginData) {
	if p.RetryCount != nil {
		m.retryCount.Observe(float64(*p.RetryCount))
	}
	if p.BufferQueueLength != nil {
		m.bufferQueueLength.Observe(float64(*p.BufferQueueLength))
	}
	if p.BufferTotalQueuedSize != nil {
		m.bufferTotalQueuedSize.Observe(float64(*p.BufferTotalQueuedSize))
	}
}
