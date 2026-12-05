// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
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
	// Disabled turns off Query Plan. By default, the recorded role must be able to assume the monitoring role.
	Disabled bool `yaml:"disabled" json:"disabled"`
	// PlanAllStatements also permits other recorded roles when the monitoring identities pass the privilege
	// checks in planRoleDecisionSQL. PostgreSQL may call database functions while planning.
	PlanAllStatements bool             `yaml:"plan_all_statements" json:"plan_all_statements"`
	Timeout           confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	// History captures the plans of the charted statements after each ranking and writes plan history events.
	// It follows Disabled, PlanAllStatements and Timeout.
	History bool `yaml:"history" json:"history"`
}

// Config is the job configuration the Functions use.
type Config struct {
	Functions FunctionsConfig
	// Timeout is the job `timeout`, the default query budget of a Function.
	Timeout time.Duration
}

const defaultTopQueriesLimit = 500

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
