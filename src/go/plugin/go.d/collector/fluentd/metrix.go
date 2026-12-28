// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// pluginMetrics has the instruments of one plugin.
type pluginMetrics struct {
	retryCount            metrix.SnapshotGauge
	bufferQueueLength     metrix.SnapshotGauge
	bufferTotalQueuedSize metrix.SnapshotGauge
}

func newPluginMetrics(meter metrix.SnapshotMeter, pluginID string) *pluginMetrics {
	meter = meter.WithLabels(metrix.Label{Key: "plugin_id", Value: pluginID})
	return &pluginMetrics{
		retryCount:            meter.Gauge("retry_count"),
		bufferQueueLength:     meter.Gauge("buffer_queue_length"),
		bufferTotalQueuedSize: meter.Gauge("buffer_total_queued_size"),
	}
}

func (m *pluginMetrics) observe(stats pluginStats) {
	observeReported(m.retryCount, stats.RetryCount)
	observeReported(m.bufferQueueLength, stats.BufferQueueLength)
	observeReported(m.bufferTotalQueuedSize, stats.BufferTotalQueuedSize)
}

func observeReported(gauge metrix.SnapshotGauge, value *int64) {
	if value != nil {
		gauge.Observe(float64(*value))
	}
}
