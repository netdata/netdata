// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Password           string           `yaml:"password"                      json:"password"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("address is not set")
	}
	if c.Password == "" {
		return errors.New("password is not set")
	}
	return nil
}
