// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentity names the monitored server for high availability by the host
// and port of its address; without a port the driver uses 28015. A Unix
// socket is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetFromAddressKey(decode, c.Address, 28015)
}
