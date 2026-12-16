// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"math"
	"time"
)

func (c *Collector) writeMetrics(now time.Time) {
	for _, p := range c.tcpPorts {
		p.writeMetrics(now)
	}
	for _, p := range c.udpPorts {
		p.writeMetrics(now)
	}
}

func (p *tcpPort) writeMetrics(now time.Time) {
	p.metrics.status.Enable(p.status.name)
	p.metrics.statusDuration.Observe(p.status.wholeSeconds(now))
	p.metrics.latency.Observe(float64(p.latency.Milliseconds()))
}

func (p *udpPort) writeMetrics(now time.Time) {
	switch {
	case p.status.name == "":
		// No check has had a result yet, so the port has no charts.
	case !p.hasResult():
		p.metrics.observe(math.NaN(), math.NaN(), math.NaN())
	case p.status.name == udpStatusClosed:
		p.metrics.observe(0, 1, p.status.wholeSeconds(now))
	default:
		p.metrics.observe(1, 0, p.status.wholeSeconds(now))
	}
}
