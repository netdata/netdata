// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mongodb/mongofunc"
)

type Config struct {
	Vnode              string                    `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int                       `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                       `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	URI                string                    `yaml:"uri"                           json:"uri"`
	Timeout            confopt.Duration          `yaml:"timeout,omitempty"             json:"timeout"`
	Databases          matcher.SimpleExpr        `yaml:"databases,omitempty"           json:"databases"`
	Functions          mongofunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

func (c *Collector) validateConfig() error {
	if c.URI == "" {
		return errors.New("connection URI is empty")
	}
	return nil
}
