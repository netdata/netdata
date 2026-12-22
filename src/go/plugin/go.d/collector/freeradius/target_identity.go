// SPDX-License-Identifier: GPL-3.0-or-later

package freeradius

import (
	"net"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored server for high availability by its
// address and status port, which the configuration keeps apart. The port
// decodes as a string so that a reference decodes too. A local address is
// local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Address string `yaml:"address"`
		Port    string `yaml:"port"`
	}{Address: c.Address, Port: strconv.Itoa(c.Port)}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	address := strings.TrimSpace(cfg.Address)
	if address == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.AddressTarget(net.JoinHostPort(address, strings.TrimSpace(cfg.Port)), 0)
}
