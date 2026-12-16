// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import "time"

const (
	udpStatusOpenFiltered = "open_filtered"
	udpStatusClosed       = "closed"
)

const minUDPReplyTimeout = 100 * time.Millisecond

type udpPort struct {
	address string
	metrics udpMetrics

	status portStatus
	err    error // why the last check has no result
}

func (c *Collector) checkUDPPort(p *udpPort) {
	open, err := c.scanUDP(p.address, udpReplyTimeout(c.Timeout.Duration()))
	p.err = err
	if err != nil {
		return
	}

	if open {
		p.status.set(udpStatusOpenFiltered)
	} else {
		p.status.set(udpStatusClosed)
	}
}

func (p *udpPort) hasResult() bool {
	return p.err == nil
}

// udpReplyTimeout returns how long to wait for an ICMP reply: an open port uses up all of it in every check.
func udpReplyTimeout(timeout time.Duration) time.Duration {
	return max(minUDPReplyTimeout, timeout*7/10)
}
