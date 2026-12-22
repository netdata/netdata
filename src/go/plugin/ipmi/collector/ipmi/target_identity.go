// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ipmi

import (
	"net"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored BMC for high availability. The lan and
// lanplus drivers reach a BMC over the network: its hostname and port name it,
// and a port that is omitted or 0 is the RMCP port. The open driver reads the
// BMC of the Agent's own host through the local device, which is local to
// each Agent. A driver that is not one of these, such as a secret reference,
// declares nothing. The port decodes as a string so that a reference decodes
// too.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Driver   string `yaml:"driver"`
		Hostname string `yaml:"hostname"`
		Port     string `yaml:"port"`
	}{Driver: c.Driver, Hostname: c.Hostname, Port: strconv.Itoa(c.Port)}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	switch cfg.Driver {
	case driverOpen:
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	case driverLAN, driverLANPlus:
	default:
		return ownershipunit.TargetIdentity{}, nil
	}
	host, port := strings.TrimSpace(cfg.Hostname), strings.TrimSpace(cfg.Port)
	if host == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	if n, err := strconv.ParseUint(port, 10, 16); err == nil && n == 0 {
		port = ""
	}
	return ownershipunit.AddressTarget(net.JoinHostPort(host, port), defaultPort)
}
