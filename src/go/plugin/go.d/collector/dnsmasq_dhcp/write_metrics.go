// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

// writeMetrics publishes every value on each collection: snapshot gauges that are not written leave a gap.
func (c *Collector) writeMetrics() {
	c.metrics.ipv4Ranges.Observe(float64(len(c.ranges) - c.ipv6Ranges))
	c.metrics.ipv6Ranges.Observe(float64(c.ipv6Ranges))
	c.metrics.ipv4Hosts.Observe(float64(len(c.hosts) - c.ipv6Hosts))
	c.metrics.ipv6Hosts.Observe(float64(c.ipv6Hosts))

	for _, r := range c.ranges {
		r.gauges.allocatedLeases.Observe(float64(r.allocated))
		r.gauges.utilization.Observe(r.utilization)
	}
}
