// SPDX-License-Identifier: GPL-3.0-or-later

package mq

import (
	"net"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored queue manager for high availability by
// the host and port of the listener the client connects to. A listener port
// belongs to one queue manager, so the queue manager name and the channel
// select nothing more. The port decodes as a string so that a reference
// decodes too. A local host is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Host string `yaml:"host"`
		Port string `yaml:"port"`
	}{Host: c.Config.Host, Port: strconv.Itoa(c.Config.Port)}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	host := strings.TrimSpace(cfg.Host)
	if host == "" {
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.AddressTarget(net.JoinHostPort(host, strings.TrimSpace(cfg.Port)), 0)
}
