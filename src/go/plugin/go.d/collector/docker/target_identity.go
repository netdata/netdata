// SPDX-License-Identifier: GPL-3.0-or-later

package docker

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// dockerHostPorts are the schemes the Docker client dials over TCP, each with
// the port it uses when the address names none. The client sends every one of
// them as plain HTTP to the address as written (it uses TLS only with a TLS
// configuration, which the collector never sets), so the port is always 80.
var dockerHostPorts = map[string]int{"tcp": 80, "http": 80, "https": 80}

// TargetIdentity names the monitored Docker daemon for high availability by
// the host and port of its address, a Docker host URL such as tcp://host:2375.
// A unix socket or a Windows named pipe (npipe) is local to each Agent. Any
// other scheme, such as ssh, needs a connection helper the collector does not
// use, and declares nothing.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Address string `yaml:"address"`
	}{Address: c.Address}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	address := strings.TrimSpace(cfg.Address)
	scheme, _, _ := strings.Cut(address, "://")
	switch scheme = strings.ToLower(scheme); {
	case scheme == "unix", scheme == "npipe":
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	case dockerHostPorts[scheme] == 0:
		return ownershipunit.TargetIdentity{}, nil
	}
	return ownershipunit.URLTarget(address, dockerHostPorts)
}
