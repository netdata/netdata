// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored domain for high availability: a WHOIS
// query asks about the domain, whichever server answers. The domain is
// lowercased without a trailing dot; one that is not literal, such as a
// secret reference, declares nothing.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Source string `yaml:"source"`
	}{Source: c.Source}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	domain := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(cfg.Source)), ".")
	if !ownershipunit.LiteralHost(domain) {
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{"domain": domain}}, nil
}
