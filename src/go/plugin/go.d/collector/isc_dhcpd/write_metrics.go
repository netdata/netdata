// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

// writeMetrics publishes every value on each collection: snapshot gauges that are not written leave a gap.
func (c *Collector) writeMetrics() {
	c.metrics.activeLeases.Observe(float64(c.activeLeases))

	for _, p := range c.pools {
		p.gauges.activeLeases.Observe(float64(p.activeLeases))
		p.gauges.utilization.Observe(float64(p.utilization))
	}
}
