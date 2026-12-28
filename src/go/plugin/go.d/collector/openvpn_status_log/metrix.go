// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	activeClients metrix.SnapshotGauge
	bytesReceived metrix.SnapshotCounter
	bytesSent     metrix.SnapshotCounter

	userBytesReceived  metrix.SnapshotCounter
	userBytesSent      metrix.SnapshotCounter
	userConnectionTime metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return &collectorMetrics{
		meter: meter,

		activeClients: meter.Gauge("active_clients"),
		bytesReceived: meter.Counter("bytes_received"),
		bytesSent:     meter.Counter("bytes_sent"),

		userBytesReceived:  meter.Counter("user_bytes_received"),
		userBytesSent:      meter.Counter("user_bytes_sent"),
		userConnectionTime: meter.Gauge("user_connection_time"),
	}
}

func (m *collectorMetrics) writeTotals(status *vpnStatus) {
	m.activeClients.Observe(float64(len(status.sessions)))
	m.bytesReceived.ObserveTotal(float64(status.bytesReceived))
	m.bytesSent.ObserveTotal(float64(status.bytesSent))
}

func (m *collectorMetrics) userLabels(commonName string) metrix.LabelSet {
	return m.meter.LabelSet(metrix.Label{
		Key:   "username",
		Value: commonName,
	})
}

func (m *collectorMetrics) writeUserTraffic(session clientSession, labels metrix.LabelSet) {
	m.userBytesReceived.ObserveTotal(float64(session.bytesReceived), labels)
	m.userBytesSent.ObserveTotal(float64(session.bytesSent), labels)
}

func (m *collectorMetrics) writeUserConnectionTime(seconds int64, labels metrix.LabelSet) {
	m.userConnectionTime.Observe(float64(seconds), labels)
}
