// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored pool for high availability by the
// endpoint the collector uses, in its order: a socket, which is local to each
// Agent, else the FastCGI address, else the status URL.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Socket  string `yaml:"socket"`
		Address string `yaml:"address"`
		URL     string `yaml:"url"`
	}{Socket: c.Socket, Address: c.Address, URL: c.URL}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	switch {
	case strings.TrimSpace(cfg.Socket) != "":
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	case strings.TrimSpace(cfg.Address) != "":
		return ownershipunit.AddressTarget(cfg.Address, 0)
	default:
		return ownershipunit.URLTarget(cfg.URL, nil)
	}
}
