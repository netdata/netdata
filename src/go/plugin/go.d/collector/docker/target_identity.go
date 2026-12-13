// SPDX-License-Identifier: GPL-3.0-or-later

package docker

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// TargetIdentity names the monitored Docker daemon for high availability by
// the host and port of its address, a Docker host URL such as tcp://host:2375.
// A unix socket or a Windows named pipe (npipe) is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Address string `yaml:"address"`
	}{Address: c.Address}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cfg.Address)), "npipe:") {
		return ownershipunit.TargetIdentity{}, ownershipunit.ErrLocalTarget
	}
	// The client sends a tcp host over HTTP, so a tcp URL without a port uses 80.
	return ownershipunit.URLTarget(cfg.Address, map[string]int{"tcp": 80})
}
