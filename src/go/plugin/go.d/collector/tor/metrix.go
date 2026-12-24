// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	trafficRead    metrix.SnapshotCounter
	trafficWritten metrix.SnapshotCounter
	uptime         metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return &collectorMetrics{
		trafficRead:    meter.Counter("traffic_read_bytes"),
		trafficWritten: meter.Counter("traffic_written_bytes"),
		uptime:         meter.Gauge("uptime"),
	}
}

func (m *collectorMetrics) write(info *serverInfo) {
	m.trafficRead.ObserveTotal(float64(info.bytesRead))
	m.trafficWritten.ObserveTotal(float64(info.bytesWritten))
	m.uptime.Observe(float64(info.uptime))
}
