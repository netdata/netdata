// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	sessionsRemote    metrix.SnapshotGauge
	sessionsLocal     metrix.SnapshotGauge
	sessionsConsole   metrix.SnapshotGauge
	sessionsGraphical metrix.SnapshotGauge
	sessionsOther     metrix.SnapshotGauge
	sessionsOnline    metrix.SnapshotGauge
	sessionsClosing   metrix.SnapshotGauge
	sessionsActive    metrix.SnapshotGauge

	usersOffline   metrix.SnapshotGauge
	usersClosing   metrix.SnapshotGauge
	usersOnline    metrix.SnapshotGauge
	usersLingering metrix.SnapshotGauge
	usersActive    metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		sessionsRemote:    meter.Gauge("sessions_remote"),
		sessionsLocal:     meter.Gauge("sessions_local"),
		sessionsConsole:   meter.Gauge("sessions_type_console"),
		sessionsGraphical: meter.Gauge("sessions_type_graphical"),
		sessionsOther:     meter.Gauge("sessions_type_other"),
		sessionsOnline:    meter.Gauge("sessions_state_online"),
		sessionsClosing:   meter.Gauge("sessions_state_closing"),
		sessionsActive:    meter.Gauge("sessions_state_active"),
		usersOffline:      meter.Gauge("users_state_offline"),
		usersClosing:      meter.Gauge("users_state_closing"),
		usersOnline:       meter.Gauge("users_state_online"),
		usersLingering:    meter.Gauge("users_state_lingering"),
		usersActive:       meter.Gauge("users_state_active"),
	}
}

func (m *collectorMetrics) observe(s loginCounts) {
	m.sessionsRemote.Observe(s.sessionsRemote)
	m.sessionsLocal.Observe(s.sessionsLocal)
	m.sessionsConsole.Observe(s.sessionsConsole)
	m.sessionsGraphical.Observe(s.sessionsGraphical)
	m.sessionsOther.Observe(s.sessionsOther)
	m.sessionsOnline.Observe(s.sessionsOnline)
	m.sessionsClosing.Observe(s.sessionsClosing)
	m.sessionsActive.Observe(s.sessionsActive)

	m.usersOffline.Observe(s.usersOffline)
	m.usersClosing.Observe(s.usersClosing)
	m.usersOnline.Observe(s.usersOnline)
	m.usersLingering.Observe(s.usersLingering)
	m.usersActive.Observe(s.usersActive)
}
