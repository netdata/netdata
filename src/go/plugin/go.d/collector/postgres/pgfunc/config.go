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
	// Disabled turns the query-plan Function off. It is on by default: by default it plans a statement only when the
	// statement's role can already act as the monitoring role, so planning its functions (EXPLAIN constant-folds
	// IMMUTABLE functions and evaluates STABLE ones while planning) grants no privileges the statement did not have.
	Disabled bool `yaml:"disabled" json:"disabled"`
	// PlanAllStatements widens planning to every listed statement regardless of its role, but only when the monitoring
	// role is not a superuser and is not a member of a superuser, server-program or server-file role. It is off by
	// default: with it on, planning can run functions defined in the monitored database with the monitoring role's
	// privileges, so grant that role only what you would trust view and function authors with, and never use a superuser.
	PlanAllStatements bool             `yaml:"plan_all_statements" json:"plan_all_statements"`
	Timeout           confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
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
