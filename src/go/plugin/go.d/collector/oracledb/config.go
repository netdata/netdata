// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/oracledb/oracledbfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/oracledsn"
)

type Config struct {
	Vnode              string              `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int                 `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                 `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	DSN                string              `yaml:"dsn"                           json:"dsn"`
	Timeout            confopt.Duration    `yaml:"timeout,omitempty"             json:"timeout"`
	Functions          oracledbfunc.Config `yaml:"functions,omitempty"           json:"functions"`
}

func defaultConfig() Config {
	return Config{
		Timeout: confopt.Duration(2 * time.Second),
		Functions: oracledbfunc.Config{
			TopQueries: oracledbfunc.QueryConfig{
				Limit: oracledbfunc.DefaultLimit,
			},
			RunningQueries: oracledbfunc.QueryConfig{
				Limit: oracledbfunc.DefaultLimit,
			},
		},
	}
}

func (c *Collector) validateConfig() error {
	if c.DSN == "" {
		return errors.New("invalid oracle DSN: dsn required but not set")
	}
	return oracledsn.Validate(c.DSN)
}
