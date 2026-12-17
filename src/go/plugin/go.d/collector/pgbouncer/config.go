// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	DSN                string           `yaml:"dsn"                           json:"dsn"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
}

func defaultConfig() Config {
	return Config{
		DSN:     "postgres://postgres:postgres@127.0.0.1:6432/pgbouncer",
		Timeout: confopt.Duration(time.Second),
	}
}

func (c *Collector) validateConfig() error {
	if c.DSN == "" {
		return errors.New("'dsn' not set")
	}
	return nil
}
