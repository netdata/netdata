// SPDX-License-Identifier: GPL-3.0-or-later

package synthetic

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentity names the audited site for high availability by the host and
// port of the lighthouse job's URL, whether the operator runs that server or
// not. Jobs that audit pages of one site share a target. A local host is
// local to each Agent.
func (c *Lighthouse) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	return ownershipunit.TargetFromURLKey(decode, c.LighthouseConfig.URL, nil)
}
