// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/rethinkdb/rethinkdbfunc"
)

type Config struct {
	Vnode              string                        `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int                           `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                           `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string                        `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration              `yaml:"timeout,omitempty"             json:"timeout"`
	Username           string                        `yaml:"username,omitempty"            json:"username"`
	Password           string                        `yaml:"password,omitempty"            json:"password"`
	Functions          rethinkdbfunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

func (c *Collector) validateConfig() error {
	if c.Address == "" {
		return errors.New("'address' not set")
	}
	return nil
}
