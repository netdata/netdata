// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// healthStates are the pool and vdev states that have a dimension, as zpool prints them in lower case. Hot spares
// report other states, avail and inuse.
var healthStates = []string{"online", "degraded", "faulted", "offline", "unavail", "removed", "suspended"}

// poolMetrics holds the instruments of one pool and of its vdevs.
type poolMetrics struct {
	health        metrix.StateSetInstrument
	usedBytes     metrix.SnapshotGauge
	freeBytes     metrix.SnapshotGauge
	utilization   metrix.SnapshotGauge
	fragmentation metrix.SnapshotGauge

	vdevHealth map[string]metrix.StateSetInstrument // by vdev path
}

func newPoolMetrics(store metrix.CollectorStore, metricPrefix, name string) *poolMetrics {
	meter := store.Write().SnapshotMeter(metricPrefix).WithLabels(metrix.Label{
		Key:   "pool",
		Value: name,
	})
	return &poolMetrics{
		health:        meter.StateSet("pool_health_state", metrix.WithStateSetStates(healthStates...)),
		usedBytes:     meter.Gauge("pool_used_bytes"),
		freeBytes:     meter.Gauge("pool_free_bytes"),
		utilization:   meter.Gauge("pool_utilization"),
		fragmentation: meter.Gauge("pool_fragmentation"),
		vdevHealth:    make(map[string]metrix.StateSetInstrument),
	}
}

func newVdevHealth(store metrix.CollectorStore, metricPrefix, pool, path string) metrix.StateSetInstrument {
	meter := store.Write().SnapshotMeter(metricPrefix).WithLabels(
		metrix.Label{
			Key:   "pool",
			Value: pool,
		},
		metrix.Label{
			Key:   "vdev",
			Value: path,
		},
	)
	return meter.StateSet("vdev_health_state", metrix.WithStateSetStates(healthStates...))
}
