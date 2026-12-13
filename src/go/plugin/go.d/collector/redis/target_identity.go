// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/redisurl"
)

// TargetIdentity names the monitored server for high availability by the host
// and port of its address, a redis URL read by redisurl.Target.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Address string `yaml:"address"`
	}{Address: c.Address}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return redisurl.Target(cfg.Address)
}
