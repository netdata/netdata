// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

const defaultRunningQueriesLimit = 500

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Address            string           `yaml:"address"                       json:"address"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Username           string           `yaml:"username,omitempty"            json:"username"`
	Password           string           `yaml:"password,omitempty"            json:"password"`
	Functions          FunctionsConfig  `yaml:"functions,omitempty"           json:"functions"`
}

type FunctionsConfig struct {
	RunningQueries RunningQueriesConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

type RunningQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func (c Config) runningQueriesTimeout() time.Duration {
	if c.Functions.RunningQueries.Timeout == 0 {
		return c.Timeout.Duration()
	}
	return c.Functions.RunningQueries.Timeout.Duration()
}

func (c Config) runningQueriesLimit() int {
	if c.Functions.RunningQueries.Limit <= 0 {
		return defaultRunningQueriesLimit
	}
	return c.Functions.RunningQueries.Limit
}
