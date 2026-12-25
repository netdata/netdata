// SPDX-License-Identifier: GPL-3.0-or-later

package nginxunit

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	requests metrix.SnapshotCounter
	accepted metrix.SnapshotCounter
	closed   metrix.SnapshotCounter
	active   metrix.SnapshotGauge
	idle     metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		requests: meter.Counter("requests_total"),
		accepted: meter.Counter("connections_accepted_total"),
		closed:   meter.Counter("connections_closed_total"),
		active:   meter.Gauge("connections_active"),
		idle:     meter.Gauge("connections_idle"),
	}
}

func (m *collectorMetrics) observe(status *statusResponse) {
	m.requests.ObserveTotal(float64(status.Requests.Total))
	m.accepted.ObserveTotal(float64(status.Connections.Accepted))
	m.closed.ObserveTotal(float64(status.Connections.Closed))
	m.active.Observe(float64(status.Connections.Active))
	m.idle.Observe(float64(status.Connections.Idle))
}
