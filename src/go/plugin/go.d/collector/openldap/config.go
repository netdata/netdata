// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	URL                string           `yaml:"url"                           json:"url"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Username           string           `yaml:"username"                      json:"username"`
	Password           string           `yaml:"password"                      json:"password"`
	tlscfg.TLSConfig   `yaml:",inline" json:""`
}

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("url is not set")
	}
	if c.Username == "" {
		return errors.New("username is not set")
	}
	return nil
}
