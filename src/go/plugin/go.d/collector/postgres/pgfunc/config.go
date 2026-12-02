// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// FunctionsConfig is the `functions` section of a postgres job.
type FunctionsConfig struct {
	TopQueries TopQueriesConfig `yaml:"top_queries,omitempty" json:"top_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled" json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty" json:"limit"`
}

// Config is the job configuration the Functions use.
type Config struct {
	Functions FunctionsConfig
	// Timeout is the job `timeout`, the default query budget of a Function.
	Timeout time.Duration
}

const defaultTopQueriesLimit = 500

func (c Config) topQueriesTimeout() time.Duration {
	if c.Functions.TopQueries.Timeout == 0 {
		return c.Timeout
	}
	return c.Functions.TopQueries.Timeout.Duration()
}

func (c Config) topQueriesLimit() int {
	if c.Functions.TopQueries.Limit <= 0 {
		return defaultTopQueriesLimit
	}
	return c.Functions.TopQueries.Limit
}
