// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import "github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"

// redisPorts are the ports a redis URL uses when it names none, as
// redis.ParseURL sets them.
var redisPorts = map[string]int{"redis": 6379, "rediss": 6379}

// TargetIdentity names the monitored server for high availability by the host
// and port of its address, a redis URL. Credentials and the database are not
// part of it. A unix URL is local to each Agent.
func (c *Collector) TargetIdentity(decode func(into any) error) (ownershipunit.TargetIdentity, error) {
	cfg := struct {
		Address string `yaml:"address"`
	}{Address: c.Address}
	if err := decode(&cfg); err != nil {
		return ownershipunit.TargetIdentity{}, err
	}
	return ownershipunit.URLTarget(cfg.Address, redisPorts)
}
