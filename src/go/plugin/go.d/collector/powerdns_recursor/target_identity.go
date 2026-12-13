// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentity names the monitored server for high availability by the host
// and port of its URL. Credentials, path and query are not part of it.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetFromURLKey(decode, c.URL, nil)
}
