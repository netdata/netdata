// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"errors"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/cloudauth"
)

type Config struct {
	Name                string                    `yaml:"name,omitempty"                json:"name,omitempty"`
	Vnode               string                    `yaml:"vnode,omitempty"               json:"vnode"`
	UpdateEvery         int                       `yaml:"update_every,omitempty"        json:"update_every"`
	AutoDetectionRetry  int                       `yaml:"autodetection_retry,omitempty" json:"autodetection_retry"`
	DSN                 string                    `yaml:"dsn"                           json:"dsn"`
	Timeout             confopt.Duration          `yaml:"timeout,omitempty"             json:"timeout"`
	CollectDisabledJobs bool                      `yaml:"collect_disabled_jobs"         json:"collect_disabled_jobs"`
	CloudAuth           cloudauth.Config          `yaml:"cloud_auth"                    json:"cloud_auth"`
	Functions           mssqlfunc.FunctionsConfig `yaml:"functions,omitempty"           json:"functions"`
}

func defaultConfig() Config {
	return Config{
		DSN:     "sqlserver://localhost:1433",
		Timeout: confopt.Duration(5 * time.Second),
		Functions: mssqlfunc.FunctionsConfig{
			TopQueries: mssqlfunc.TopQueriesConfig{
				Limit:          500,
				TimeWindowDays: 7,
			},
			QueryHistory: mssqlfunc.QueryHistoryConfig{
				Limit: 500,
			},
			PlanHistory: mssqlfunc.PlanHistoryConfig{
				Limit: 500,
			},
			SessionHistory: mssqlfunc.DefaultSessionHistoryConfig(),
		},
	}
}

func (c *Collector) validateConfig() error {
	if c.DSN == "" {
		return errors.New("config: dsn not set")
	}
	if _, err := c.Functions.SessionHistory.Retention.Policy(); err != nil {
		return fmt.Errorf("config: functions.session_history.%w", err)
	}
	return c.CloudAuth.Validate()
}
