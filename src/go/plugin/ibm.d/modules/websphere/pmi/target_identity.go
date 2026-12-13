// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package pmi

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentity names the monitored application server for high availability
// by the host and port of its PMI servlet URL. A local host is local to each
// Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetFromURLKey(decode, c.Config.URL, nil)
}
