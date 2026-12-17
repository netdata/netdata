// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type jailMetrics struct {
	meter  metrix.SnapshotMeter
	banned metrix.SnapshotGauge
	failed metrix.SnapshotGauge
}

func newJailMetrics(store metrix.CollectorStore) jailMetrics {
	meter := store.Write().SnapshotMeter("")
	return jailMetrics{
		meter:  meter,
		banned: meter.Gauge("jail_currently_banned"),
		failed: meter.Gauge("jail_currently_failed"),
	}
}

func (m *jailMetrics) write(jails []jailStatus) {
	for _, jail := range jails {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   "jail",
			Value: jail.name,
		})
		m.banned.Observe(float64(jail.banned), labels)
		m.failed.Observe(float64(jail.failed), labels)
	}
}
