// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdbfunc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// DefaultRunningQueriesLimit is the running-queries row limit used when none is configured.
const DefaultRunningQueriesLimit = 500

// FunctionsConfig holds the Function settings of a RethinkDB job.
type FunctionsConfig struct {
	// Timeout is the collector timeout, the fallback for Function timeouts.
	// The collector sets it; it is not a config option.
	Timeout confopt.Duration `yaml:"-" json:"-"`

	RunningQueries RunningQueriesConfig `yaml:"running_queries,omitempty" json:"running_queries"`
}

type RunningQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

func (c FunctionsConfig) runningQueriesTimeout() time.Duration {
	if c.RunningQueries.Timeout == 0 {
		return c.Timeout.Duration()
	}
	return c.RunningQueries.Timeout.Duration()
}

func (c FunctionsConfig) runningQueriesLimit() int {
	if c.RunningQueries.Limit <= 0 {
		return DefaultRunningQueriesLimit
	}
	return c.RunningQueries.Limit
}
