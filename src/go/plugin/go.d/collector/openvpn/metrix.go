// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	activeClients metrix.SnapshotGauge
	bytesIn       metrix.SnapshotCounter
	bytesOut      metrix.SnapshotCounter

	userBytesReceived  metrix.SnapshotCounter
	userBytesSent      metrix.SnapshotCounter
	userConnectionTime metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return &collectorMetrics{
		meter: meter,

		activeClients: meter.Gauge("active_clients"),
		bytesIn:       meter.Counter("bytes_in"),
		bytesOut:      meter.Counter("bytes_out"),

		userBytesReceived:  meter.Counter("user_bytes_received"),
		userBytesSent:      meter.Counter("user_bytes_sent"),
		userConnectionTime: meter.Gauge("user_connection_time"),
	}
}

func (m *collectorMetrics) writeLoadStats(stats *loadStats) {
	m.activeClients.Observe(float64(stats.clients))
	m.bytesIn.ObserveTotal(float64(stats.bytesIn))
	m.bytesOut.ObserveTotal(float64(stats.bytesOut))
}

func (m *collectorMetrics) writeUserSession(session clientSession, serverTime int64) {
	labels := m.meter.LabelSet(metrix.Label{
		Key:   "username",
		Value: usernameLabel(session.user),
	})
	m.userBytesReceived.ObserveTotal(float64(session.bytesReceived), labels)
	m.userBytesSent.ObserveTotal(float64(session.bytesSent), labels)
	m.userConnectionTime.Observe(float64(serverTime-session.connectedSince), labels)
}
