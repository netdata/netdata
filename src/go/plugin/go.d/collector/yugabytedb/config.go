// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/yugabytedb/yugabytedbfunc"
)

type Config struct {
	Vnode              string                         `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int                            `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int                            `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Functions          yugabytedbfunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`

	web.HTTPConfig `yaml:",inline" json:""`
}

func (c *Collector) validateConfig() error {
	if c.URL == "" {
		return errors.New("URL is not set")
	}
	return nil
}
