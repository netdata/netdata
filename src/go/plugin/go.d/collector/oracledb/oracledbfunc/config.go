// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// DefaultLimit is the row limit of a Function when none is configured.
const DefaultLimit = 500

// Config is the `functions` section of an oracledb job.
type Config struct {
	TopQueries     QueryConfig `yaml:"top_queries,omitempty"     json:"top_queries"`
	RunningQueries QueryConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

// QueryConfig holds the settings of one Function.
type QueryConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

// withDefaults fills an unset timeout with the job timeout and an unset limit with DefaultLimit.
func (cfg QueryConfig) withDefaults(timeout confopt.Duration) QueryConfig {
	if cfg.Timeout == 0 {
		cfg.Timeout = timeout
	}
	if cfg.Limit <= 0 {
		cfg.Limit = DefaultLimit
	}
	return cfg
}
