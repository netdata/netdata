// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// FunctionsConfig is the `functions` section of a postgres job.
type FunctionsConfig struct {
	TopQueries TopQueriesConfig `yaml:"top_queries,omitempty" json:"top_queries"`
	QueryPlan  QueryPlanConfig  `yaml:"query_plan,omitempty" json:"query_plan"`
}

type TopQueriesConfig struct {
	Disabled bool             `yaml:"disabled" json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty" json:"limit"`
}

type QueryPlanConfig struct {
	// Enabled turns the query-plan Function on; it is off by default. Planning a statement can run functions defined in
	// the monitored database with the monitoring role's privileges (EXPLAIN constant-folds IMMUTABLE functions and
	// evaluates STABLE ones during planning), so the operator opts in after granting the role only trusted privileges.
	// go.d spells an off-by-default capability as `enabled` (as snmp and snmp_traps do), not a double-negative
	// `disabled: false`.
	Enabled bool             `yaml:"enabled" json:"enabled"`
	Timeout confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
}

// Config is the job configuration the Functions use.
type Config struct {
	Functions FunctionsConfig
	// Timeout is the job `timeout`, the default query budget of a Function.
	Timeout time.Duration
}

const defaultTopQueriesLimit = 500

// functionTimeout bounds one Function request and names the option that sets it.
type functionTimeout struct {
	option string
	value  time.Duration
}

// String says what the timeout is and which option sets it.
func (t functionTimeout) String() string {
	return fmt.Sprintf("the Function timeout is %s (%s)", t.value, t.option)
}

func (c Config) topQueriesTimeout() functionTimeout {
	if c.Functions.TopQueries.Timeout == 0 {
		return c.runningQueriesTimeout()
	}
	return functionTimeout{option: "functions.top_queries.timeout", value: c.Functions.TopQueries.Timeout.Duration()}
}

func (c Config) queryPlanTimeout() functionTimeout {
	if c.Functions.QueryPlan.Timeout == 0 {
		return c.runningQueriesTimeout()
	}
	return functionTimeout{
		option: "functions.query_plan.timeout",
		value:  c.Functions.QueryPlan.Timeout.Duration(),
	}
}

func (c Config) runningQueriesTimeout() functionTimeout {
	return functionTimeout{option: "timeout", value: c.Timeout}
}

func (c Config) topQueriesLimit() int {
	if c.Functions.TopQueries.Limit <= 0 {
		return defaultTopQueriesLimit
	}
	return c.Functions.TopQueries.Limit
}
