// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	readBytes    metrix.SnapshotCounter
	writtenBytes metrix.SnapshotCounter
	uptime       metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		readBytes:    meter.Counter("traffic_read_bytes"),
		writtenBytes: meter.Counter("traffic_written_bytes"),
		uptime:       meter.Gauge("uptime"),
	}
}

func (m collectorMetrics) observe(info serverInfo) {
	if info.readBytes != nil {
		m.readBytes.ObserveTotal(float64(*info.readBytes))
	}
	if info.writtenBytes != nil {
		m.writtenBytes.ObserveTotal(float64(*info.writtenBytes))
	}
	if info.uptime != nil {
		m.uptime.Observe(float64(*info.uptime))
	}
}
