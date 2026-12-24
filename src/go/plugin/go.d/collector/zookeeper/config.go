// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	UseTLS             bool             `yaml:"use_tls,omitempty"             json:"use_tls"`
	tlscfg.TLSConfig   `yaml:",inline" json:""`
}

func defaultConfig() Config {
	return Config{
		Address: "127.0.0.1:2181",
		Timeout: confopt.Duration(time.Second),
	}
}

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("address is not set")
	}
	return nil
}
