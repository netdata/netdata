// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"errors"
	"fmt"
	"strings"
)

type (
	Config struct {
		UpdateEvery        int          `yaml:"update_every,omitempty"        json:"update_every"`
		AutoDetectionRetry int          `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
		LeasesPath         string       `yaml:"leases_path"                   json:"leases_path"`
		Pools              []PoolConfig `yaml:"pools"                         json:"pools"`
	}
	PoolConfig struct {
		Name     string `yaml:"name"     json:"name"`
		Networks string `yaml:"networks" json:"networks"`
	}
)

func (c *Collector) validateConfig() error {
	if c.LeasesPath == "" {
		return errors.New("leases_path is not set")
	}
	if len(c.Pools) == 0 {
		return errors.New("pools is not set")
	}
	for i, cfg := range c.Pools {
		if cfg.Name == "" {
			return fmt.Errorf("pool %d: name is not set", i+1)
		}
		if strings.TrimSpace(cfg.Networks) == "" {
			return fmt.Errorf("pool %q: networks is not set", cfg.Name)
		}
	}
	return nil
}
