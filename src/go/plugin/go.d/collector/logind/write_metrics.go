// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

func (m *metrics) write(counts loginCounts) {
	m.sessions.write(counts.sessions)
	m.users.write(counts.users)
}

func (m *sessionMetrics) write(counts sessionCounts) {
	m.remote.Observe(float64(counts.remote))
	m.local.Observe(float64(counts.local))

	m.console.Observe(float64(counts.console))
	m.graphical.Observe(float64(counts.graphical))
	m.other.Observe(float64(counts.other))

	m.online.Observe(float64(counts.online))
	m.active.Observe(float64(counts.active))
	m.closing.Observe(float64(counts.closing))
}

func (m *userMetrics) write(counts userCounts) {
	m.offline.Observe(float64(counts.offline))
	m.lingering.Observe(float64(counts.lingering))
	m.online.Observe(float64(counts.online))
	m.active.Observe(float64(counts.active))
	m.closing.Observe(float64(counts.closing))
}
