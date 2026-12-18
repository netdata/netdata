// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"net"
)

// initChronyc returns the chronyc runner for a job on the chronyd host, and nil for any other job: chronyd answers
// serverstats only on its Unix socket. An address without a port also gets nil; connecting reports that error.
func (c *Collector) initChronyc() chronycRunner {
	host, _, err := net.SplitHostPort(c.Address)
	if err != nil || !isLocalhost(host) {
		return nil
	}
	return newNdsudoChronyc(c.Timeout.Duration(), c.Logger)
}

func isLocalhost(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}
