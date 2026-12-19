// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

type collectorMetrics struct {
	ipv4Ranges metrix.SnapshotGauge
	ipv6Ranges metrix.SnapshotGauge
	ipv4Hosts  metrix.SnapshotGauge
	ipv6Hosts  metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		ipv4Ranges: meter.Gauge("ipv4_dhcp_ranges"),
		ipv6Ranges: meter.Gauge("ipv6_dhcp_ranges"),
		ipv4Hosts:  meter.Gauge("ipv4_dhcp_hosts"),
		ipv6Hosts:  meter.Gauge("ipv6_dhcp_hosts"),
	}
}

// Keep labeled gauges only for ranges in the current configuration.
type rangeStats struct {
	network          iprange.Range
	allocated        int64
	utilization      float64
	leasesGauge      metrix.SnapshotGauge
	utilizationGauge metrix.SnapshotGauge
}

func newRangeStats(meter metrix.SnapshotMeter, network iprange.Range) rangeStats {
	meter = meter.WithLabels(metrix.Label{Key: "dhcp_range", Value: network.String()})
	return rangeStats{
		network:          network,
		leasesGauge:      meter.Gauge("dhcp_range_allocated_leases"),
		utilizationGauge: meter.Gauge("dhcp_range_utilization"),
	}
}

func (c *Collector) writeMetrics() {
	c.metrics.ipv4Ranges.Observe(float64(len(c.ranges) - c.ipv6Ranges))
	c.metrics.ipv6Ranges.Observe(float64(c.ipv6Ranges))
	c.metrics.ipv4Hosts.Observe(float64(len(c.hosts) - c.ipv6Hosts))
	c.metrics.ipv6Hosts.Observe(float64(c.ipv6Hosts))

	for i := range c.ranges {
		r := &c.ranges[i]
		r.leasesGauge.Observe(float64(r.allocated))
		r.utilizationGauge.Observe(r.utilization)
	}
}
