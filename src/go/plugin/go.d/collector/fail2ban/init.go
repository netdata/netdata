// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import "os"

func (c *Collector) initFail2banClient() fail2banClient {
	// The setup of a containerized Agent mounts the /var/run directory of the host here.
	_, err := os.Stat("/host/var/run")

	return &ndsudoFail2banClient{
		Logger:        c.Logger,
		timeout:       c.Timeout.Duration(),
		useHostSocket: err == nil,
	}
}
