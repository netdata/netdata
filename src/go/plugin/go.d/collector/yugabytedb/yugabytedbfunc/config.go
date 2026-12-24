// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// DefaultQueryLimit is the row limit of a Function when none is configured.
const DefaultQueryLimit = 500

// FunctionsConfig is the `functions` section of a yugabytedb job.
type FunctionsConfig struct {
	// Timeout is the job timeout, which a Function uses when it has none of its own.
	// The collector sets it; it is not a config option.
	Timeout confopt.Duration `yaml:"-" json:"-"`

	DSN            string      `yaml:"dsn,omitempty"             json:"dsn,omitempty"`
	TopQueries     QueryConfig `yaml:"top_queries,omitempty"     json:"top_queries"`
	RunningQueries QueryConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

// QueryConfig holds the settings of one Function.
type QueryConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func (c QueryConfig) timeoutOr(fallback confopt.Duration) time.Duration {
	if c.Timeout == 0 {
		return fallback.Duration()
	}
	return c.Timeout.Duration()
}

func (c QueryConfig) rowLimit() int {
	if c.Limit <= 0 {
		return DefaultQueryLimit
	}
	return c.Limit
}
