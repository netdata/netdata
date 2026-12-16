// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"errors"
	"net"
	"time"
)

const (
	tcpStatusSuccess = "success"
	tcpStatusFailed  = "failed"
	tcpStatusTimeout = "timeout"
)

type tcpPort struct {
	address string
	metrics tcpMetrics

	status  portStatus
	latency time.Duration // of the last successful connection
}

func (c *Collector) checkTCPPort(p *tcpPort) {
	start := time.Now()
	conn, err := c.dialTCP("tcp", p.address, c.Timeout.Duration())
	elapsed := time.Since(start)

	if err != nil {
		p.status.set(tcpErrorStatus(err))
		return
	}
	_ = conn.Close()

	p.status.set(tcpStatusSuccess)
	p.latency = elapsed
}

func tcpErrorStatus(err error) string {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return tcpStatusTimeout
	}
	return tcpStatusFailed
}
