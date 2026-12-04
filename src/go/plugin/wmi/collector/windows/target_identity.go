// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored host for high availability by its
// endpoint as configured, normalized like the generated node's fallback
// identity. The SMBIOS UUID that names the node is known only after the first
// fetch, so it cannot identify the job before it starts. Credentials,
// transport and authentication settings are not part of the identity.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Host string `yaml:"host"`
	}{Host: c.Host}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		return ownershipunit.TargetIdentity{}, publicError("host is required")
	}
	return ownershipunit.TargetIdentity{Input: map[string]string{"endpoint": canonicalEndpoint(host)}}, nil
}
