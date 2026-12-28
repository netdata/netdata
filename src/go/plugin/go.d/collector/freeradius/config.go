// SPDX-License-Identifier: GPL-3.0-or-later

package freeradius

import (
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Port               int              `yaml:"port"                          json:"port"`
	Secret             string           `yaml:"secret"                        json:"secret"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

// defaultConfig returns the listen address, port and secret that the `status` virtual server of FreeRADIUS ships with.
func defaultConfig() Config {
	return Config{
		Address: "127.0.0.1",
		Port:    18121,
		Secret:  "adminsecret",
		Timeout: confopt.Duration(time.Second),
	}
}

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("'address' not set")
	}
	if c.Port < 1 || c.Port > 65535 {
		return errors.New("'port' must be between 1 and 65535")
	}
	if c.Secret == "" {
		return errors.New("'secret' not set")
	}
	return nil
}
