// SPDX-License-Identifier: GPL-3.0-or-later

package nginx

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	active  metrix.SnapshotGauge
	reading metrix.SnapshotGauge
	writing metrix.SnapshotGauge
	waiting metrix.SnapshotGauge

	accepts  metrix.SnapshotCounter
	handled  metrix.SnapshotCounter
	requests metrix.SnapshotCounter
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		active:   meter.Gauge("connections_active"),
		reading:  meter.Gauge("connections_reading"),
		writing:  meter.Gauge("connections_writing"),
		waiting:  meter.Gauge("connections_waiting"),
		accepts:  meter.Counter("connections_accepted_total"),
		handled:  meter.Counter("connections_handled_total"),
		requests: meter.Counter("requests_total"),
	}
}

func (m *collectorMetrics) observe(s *stubStatus) {
	m.active.Observe(float64(s.active))
	m.reading.Observe(float64(s.reading))
	m.writing.Observe(float64(s.writing))
	m.waiting.Observe(float64(s.waiting))

	m.accepts.ObserveTotal(float64(s.accepts))
	m.handled.ObserveTotal(float64(s.handled))
	m.requests.ObserveTotal(float64(s.requests))
}
