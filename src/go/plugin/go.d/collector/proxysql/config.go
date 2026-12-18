// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"errors"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

const defaultTopQueriesLimit = 500

func defaultConfig() Config {
	return Config{
		DSN:     "stats:stats@tcp(127.0.0.1:6032)/",
		Timeout: confopt.Duration(time.Second),
		Functions: FunctionsConfig{
			TopQueries: TopQueriesConfig{
				Limit: defaultTopQueriesLimit,
			},
		},
	}
}

type Config struct {
	Vnode              string           `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int              `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int              `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	DSN                string           `yaml:"dsn"                           json:"dsn"`
	Timeout            confopt.Duration `yaml:"timeout,omitempty"             json:"timeout"`
	Functions          FunctionsConfig  `yaml:"functions,omitempty"           json:"functions"`
}

type FunctionsConfig struct {
	TopQueries TopQueriesConfig `yaml:"top_queries,omitempty" json:"top_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func (c Config) validateConfig() error {
	if c.DSN == "" {
		return errors.New("'dsn' not set")
	}
	return nil
}

func (c Config) topQueriesTimeout() time.Duration {
	if c.Functions.TopQueries.Timeout == 0 {
		return c.Timeout.Duration()
	}
	return c.Functions.TopQueries.Timeout.Duration()
}

func (c Config) topQueriesLimit() int {
	if c.Functions.TopQueries.Limit <= 0 {
		return defaultTopQueriesLimit
	}
	return c.Functions.TopQueries.Limit
}
