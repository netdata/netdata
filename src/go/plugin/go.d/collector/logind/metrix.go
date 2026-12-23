// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type metrics struct {
	sessions sessionMetrics
	users    userMetrics
}

func newMetrics(store metrix.CollectorStore) metrics {
	meter := store.Write().SnapshotMeter("")
	return metrics{
		sessions: newSessionMetrics(meter),
		users:    newUserMetrics(meter),
	}
}

type sessionMetrics struct {
	remote metrix.SnapshotGauge
	local  metrix.SnapshotGauge

	console   metrix.SnapshotGauge
	graphical metrix.SnapshotGauge
	other     metrix.SnapshotGauge

	online  metrix.SnapshotGauge
	active  metrix.SnapshotGauge
	closing metrix.SnapshotGauge
}

func newSessionMetrics(meter metrix.SnapshotMeter) sessionMetrics {
	return sessionMetrics{
		remote:    meter.Gauge("sessions_remote"),
		local:     meter.Gauge("sessions_local"),
		console:   meter.Gauge("sessions_type_console"),
		graphical: meter.Gauge("sessions_type_graphical"),
		other:     meter.Gauge("sessions_type_other"),
		online:    meter.Gauge("sessions_state_online"),
		active:    meter.Gauge("sessions_state_active"),
		closing:   meter.Gauge("sessions_state_closing"),
	}
}

type userMetrics struct {
	offline   metrix.SnapshotGauge
	lingering metrix.SnapshotGauge
	online    metrix.SnapshotGauge
	active    metrix.SnapshotGauge
	closing   metrix.SnapshotGauge
}

func newUserMetrics(meter metrix.SnapshotMeter) userMetrics {
	return userMetrics{
		offline:   meter.Gauge("users_state_offline"),
		lingering: meter.Gauge("users_state_lingering"),
		online:    meter.Gauge("users_state_online"),
		active:    meter.Gauge("users_state_active"),
		closing:   meter.Gauge("users_state_closing"),
	}
}
