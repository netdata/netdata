// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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

func (c *Collector) observeUser(user clientInfo, now int64) {
	m := &c.metrics
	// Keep labels local to the observation so disconnected users can expire.
	label := metrix.Label{
		Key:   "username",
		Value: usernameLabel(user.commonName),
	}
	labels := []metrix.LabelSet{m.meter.LabelSet(label)}
	m.userReceived.ObserveTotal(float64(user.bytesReceived), labels...)
	m.userSent.ObserveTotal(float64(user.bytesSent), labels...)
	if user.connectedSince <= 0 || user.connectedSince > now {
		c.Limit("invalid-connected-since", 1, time.Hour).
			Warning("skipping connection time for invalid status timestamps")
		return
	}
	m.userConnectionTime.Observe(float64(now-user.connectedSince), labels...)
}
