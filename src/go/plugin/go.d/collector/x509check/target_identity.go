// SPDX-License-Identifier: GPL-3.0-or-later

package x509check

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// TargetIdentity names the monitored endpoint for high availability by the
// host and port of its source URL, whatever its scheme (https, smtp, tcp). A
// file source is local to each Agent. Jobs that read different certificates
// from one endpoint, by server name, share the target.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Source string `yaml:"source"`
	}{Source: c.Source}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.URLTarget(cfg.Source, nil)
}
