// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"errors"
	"fmt"
)

type (
	Config struct {
		UpdateEvery int          `yaml:"update_every,omitempty" json:"update_every"`
		LeasesPath  string       `yaml:"leases_path"            json:"leases_path"`
		Pools       []PoolConfig `yaml:"pools"                  json:"pools"`
	}
	PoolConfig struct {
		Name     string `yaml:"name"     json:"name"`
		Networks string `yaml:"networks" json:"networks"`
	}
)

func (c *Collector) validateConfig() error {
	if c.Config.LeasesPath == "" {
		return errors.New("'leases_path' parameter not set")
	}
	if len(c.Config.Pools) == 0 {
		return errors.New("'pools' parameter not set")
	}
	for i, cfg := range c.Config.Pools {
		if cfg.Name == "" {
			return fmt.Errorf("'pools[%d]->pool.name' parameter not set", i+1)
		}
		if cfg.Networks == "" {
			return fmt.Errorf("'pools[%d]->pool.networks' parameter not set", i+1)
		}
	}
	return nil
}
