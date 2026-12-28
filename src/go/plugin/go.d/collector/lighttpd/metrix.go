// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	totalAccesses  metrix.SnapshotCounter
	totalKilobytes metrix.SnapshotCounter
	uptime         metrix.SnapshotGauge
	busyServers    metrix.SnapshotGauge
	idleServers    metrix.SnapshotGauge
	scoreboard     [len(scoreboardStates)]metrix.SnapshotGauge // in the order of scoreboardStates
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")

	m := collectorMetrics{
		totalAccesses:  meter.Counter("total_accesses"),
		totalKilobytes: meter.Counter("total_kilobytes"),
		uptime:         meter.Gauge("uptime_seconds"),
		busyServers:    meter.Gauge("servers_busy"),
		idleServers:    meter.Gauge("servers_idle"),
	}
	for i, state := range scoreboardStates {
		m.scoreboard[i] = meter.Gauge("scoreboard_" + state.name)
	}
	return m
}

func (m *collectorMetrics) observe(s *serverStatus) {
	observeTotal(m.totalAccesses, s.totalAccesses)
	observeTotal(m.totalKilobytes, s.totalKilobytes)
	observe(m.uptime, s.uptime)
	observe(m.busyServers, s.busyServers)
	observe(m.idleServers, s.idleServers)

	if s.scoreboard != nil {
		for i, connections := range s.scoreboard {
			m.scoreboard[i].Observe(float64(connections))
		}
	}
}

func observeTotal(counter metrix.SnapshotCounter, total *int64) {
	if total != nil {
		counter.ObserveTotal(float64(*total))
	}
}

func observe(gauge metrix.SnapshotGauge, value *int64) {
	if value != nil {
		gauge.Observe(float64(*value))
	}
}
