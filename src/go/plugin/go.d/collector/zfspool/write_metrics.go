// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// write observes the readings of one pool and its vdevs. A reading that zpool does not have, and the health of a vdev
// that was not read, get no value.
func (m *poolMetrics) write(pool *poolStatus) {
	observeHealth(m.health, pool.health)
	observeReading(m.usedBytes, pool.usedBytes)
	observeReading(m.freeBytes, pool.freeBytes)
	observeReading(m.utilization, pool.utilization)
	observeReading(m.fragmentation, pool.fragmentation)

	for path, health := range pool.vdevs {
		if health != "" {
			observeHealth(m.vdevHealth[path], health)
		}
	}
}

// observeHealth sets the reported state to 1 and all others to 0. A state without a dimension sets all of them to 0.
func observeHealth(health metrix.StateSetInstrument, state string) {
	if slices.Contains(healthStates, state) {
		health.Enable(state)
	} else {
		health.Enable()
	}
}

func observeReading(gauge metrix.SnapshotGauge, v float64) {
	if !math.IsNaN(v) {
		gauge.Observe(v)
	}
}
