// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	meter        metrix.SnapshotMeter
	activeLeases metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:        meter,
		activeLeases: meter.Gauge("active_leases_total"),
	}
}

type poolMetrics struct {
	activeLeases metrix.SnapshotGauge
	utilization  metrix.SnapshotGauge
}

func (m collectorMetrics) newPoolMetrics(name string) poolMetrics {
	meter := m.meter.WithLabels(metrix.Label{
		Key:   "dhcp_pool_name",
		Value: name,
	})
	return poolMetrics{
		activeLeases: meter.Gauge("dhcp_pool_active_leases"),
		utilization:  meter.Gauge("dhcp_pool_utilization"),
	}
}

// Even when the file is unchanged, snapshot gauges need an observation each cycle.
func (c *Collector) writeMetrics() {
	c.metrics.activeLeases.Observe(float64(c.activeLeases))
	for _, pool := range c.pools {
		pool.metrics.activeLeases.Observe(float64(pool.activeLeases))
		pool.metrics.utilization.Observe(float64(pool.utilization))
	}
}
