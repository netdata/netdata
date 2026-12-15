// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// DefaultTopQueriesLimit is the top-queries row limit used when none is configured.
const DefaultTopQueriesLimit = 500

// FunctionsConfig is the `functions` section of a mongodb job.
type FunctionsConfig struct {
	TopQueries TopQueriesConfig `yaml:"top_queries,omitempty" json:"top_queries"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

// Config is the job configuration the Functions use.
type Config struct {
	Functions FunctionsConfig
	// Timeout is the job `timeout`, which a Function uses when it has none of its own.
	Timeout time.Duration
}

func (c Config) topQueriesTimeout() time.Duration {
	if c.Functions.TopQueries.Timeout == 0 {
		return c.Timeout
	}
	return c.Functions.TopQueries.Timeout.Duration()
}

func (c Config) topQueriesLimit() int {
	if c.Functions.TopQueries.Limit <= 0 {
		return DefaultTopQueriesLimit
	}
	return c.Functions.TopQueries.Limit
}
