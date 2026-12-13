// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentity names the monitored host for high availability by its host
// alone: the ports a job checks are what it collects, not which host. A local
// host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Host string `yaml:"host"`
	}{Host: c.Host}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.AddressTarget(cfg.Host, 0)
}
