// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

type collectorMetrics struct {
	meter metrix.SnapshotMeter

	ipv4Ranges metrix.SnapshotGauge
	ipv6Ranges metrix.SnapshotGauge
	ipv4Hosts  metrix.SnapshotGauge
	ipv6Hosts  metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		meter:      meter,
		ipv4Ranges: meter.Gauge("ipv4_dhcp_ranges"),
		ipv6Ranges: meter.Gauge("ipv6_dhcp_ranges"),
		ipv4Hosts:  meter.Gauge("ipv4_dhcp_hosts"),
		ipv6Hosts:  meter.Gauge("ipv6_dhcp_hosts"),
	}
}

// rangeGauges belong to one range of the current configuration and are dropped with it.
type rangeGauges struct {
	allocatedLeases metrix.SnapshotGauge
	utilization     metrix.SnapshotGauge
}

func (m collectorMetrics) newRangeGauges(r iprange.Range) rangeGauges {
	meter := m.meter.WithLabels(metrix.Label{
		Key:   "dhcp_range",
		Value: r.String(),
	})
	return rangeGauges{
		allocatedLeases: meter.Gauge("dhcp_range_allocated_leases"),
		utilization:     meter.Gauge("dhcp_range_utilization"),
	}
}
