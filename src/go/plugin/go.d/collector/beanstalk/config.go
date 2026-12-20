// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	TubeSelector       string           `yaml:"tube_selector,omitempty"       json:"tube_selector"`
}

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("address is not set")
	}
	return nil
}
