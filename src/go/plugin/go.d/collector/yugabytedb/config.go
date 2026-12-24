// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type Config struct {
	Vnode              string          `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery        int             `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry int             `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	Functions          FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
	web.HTTPConfig     `                yaml:",inline"                       json:""`
}

type FunctionsConfig struct {
	DSN            string               `yaml:"dsn,omitempty"             json:"dsn,omitempty"`
	TopQueries     TopQueriesConfig     `yaml:"top_queries,omitempty"     json:"top_queries"`
	RunningQueries RunningQueriesConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

type RunningQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}
