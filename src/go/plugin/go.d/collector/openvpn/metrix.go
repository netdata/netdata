// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/openvpn/client"
)

type metrics struct {
	meter              metrix.SnapshotMeter
	clients            metrix.SnapshotGauge
	bytesIn            metrix.SnapshotCounter
	bytesOut           metrix.SnapshotCounter
	userReceived       metrix.SnapshotCounter
	userSent           metrix.SnapshotCounter
	userConnectionTime metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		meter:              meter,
		clients:            meter.Gauge("active_clients"),
		bytesIn:            meter.Counter("bytes_in_total"),
		bytesOut:           meter.Counter("bytes_out_total"),
		userReceived:       meter.Counter("user_received_bytes_total"),
		userSent:           meter.Counter("user_sent_bytes_total"),
		userConnectionTime: meter.Gauge("user_connection_time_seconds"),
	}
}

func (m *metrics) observeUser(name string, user client.User, now int64) {
	// Keep labels local to the observation so disconnected users can expire.
	label := metrix.Label{
		Key:   "username",
		Value: usernameLabel(name),
	}
	labels := []metrix.LabelSet{m.meter.LabelSet(label)}
	m.userReceived.ObserveTotal(float64(user.BytesReceived), labels...)
	m.userSent.ObserveTotal(float64(user.BytesSent), labels...)
	m.userConnectionTime.Observe(float64(now-user.ConnectedSince), labels...)
}
