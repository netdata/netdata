// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"cmp"
	"errors"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

type FunctionsConfig struct {
	TopQueries     TopQueriesConfig     `yaml:"top_queries,omitempty"     json:"top_queries"`
	QueryHistory   QueryHistoryConfig   `yaml:"query_history,omitempty"   json:"query_history"`
	QueryPlan      QueryPlanConfig      `yaml:"query_plan,omitempty"      json:"query_plan"`
	PlanHistory    PlanHistoryConfig    `yaml:"plan_history,omitempty"    json:"plan_history"`
	RunningQueries RunningQueriesConfig `yaml:"running_queries,omitempty" json:"running_queries"`
	SessionHistory SessionHistoryConfig `yaml:"session_history,omitempty" json:"session_history"`
	DeadlockInfo   DeadlockInfoConfig   `yaml:"deadlock_info,omitempty"   json:"deadlock_info"`
	ErrorInfo      ErrorInfoConfig      `yaml:"error_info,omitempty"      json:"error_info"`
}

type TopQueriesConfig struct {
	Disabled       bool             `yaml:"disabled"                   json:"disabled"`
	Timeout        confopt.Duration `yaml:"timeout,omitempty"          json:"timeout"`
	Limit          int              `yaml:"limit,omitempty"            json:"limit"`
	TimeWindowDays int              `yaml:"time_window_days,omitempty" json:"time_window_days"`
}

type QueryHistoryConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

type QueryPlanConfig struct {
	Disabled   bool             `yaml:"disabled"          json:"disabled"`
	Timeout    confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	ShowValues bool             `yaml:"show_values"       json:"show_values"`
}

type PlanHistoryConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
	Limit    int              `yaml:"limit,omitempty"   json:"limit"`
}

type RunningQueriesConfig struct {
	Disabled bool             `yaml:"disabled"          json:"disabled"`
	Timeout  confopt.Duration `yaml:"timeout,omitempty" json:"timeout"`
}

// SessionHistoryConfig belongs to two Functions, Blocking History and Session History, which read what the job stores.
type SessionHistoryConfig struct {
	Enabled          bool                          `yaml:"enabled"                      json:"enabled"`
	EventSessionName string                        `yaml:"event_session_name,omitempty" json:"event_session_name"`
	Retention        SessionHistoryRetentionConfig `yaml:"retention,omitempty"          json:"retention"`
}

type SessionHistoryRetentionConfig struct {
	MaxSize     string `yaml:"max_size,omitempty"     json:"max_size"`
	MaxDuration string `yaml:"max_duration,omitempty" json:"max_duration"`
}

const defaultBlockedProcessSessionName = "netdata_blocked_processes"

// defaultSessionHistoryConfig returns the options of a job that does not set them.
func defaultSessionHistoryConfig() SessionHistoryConfig {
	return SessionHistoryConfig{
		EventSessionName: defaultBlockedProcessSessionName,
		Retention: SessionHistoryRetentionConfig{
			MaxSize:     "2GB",
			MaxDuration: "30d",
		},
	}
}

// BlockedProcessSessionName is the Extended Events session with the blocked process reports.
func (c SessionHistoryConfig) BlockedProcessSessionName() string {
	return cmp.Or(strings.TrimSpace(c.EventSessionName), defaultBlockedProcessSessionName)
}

// Policy returns the limits of the stream. The history holds query text, so its age is always limited.
func (c SessionHistoryRetentionConfig) Policy() (eventjournal.Policy, error) {
	const minSize, minDuration = 256 << 20, 24 * time.Hour // a stream needs room for about 20 files
	policy := sessionhistory.DefaultPolicy()
	configured, err := eventjournal.RetentionConfig{
		MaxSize:     &c.MaxSize,
		MaxDuration: &c.MaxDuration,
	}.Policy(policy.MaxSize)
	if err != nil {
		return eventjournal.Policy{}, err
	}
	if configured.MaxSize < minSize {
		return eventjournal.Policy{}, errors.New("retention.max_size must be at least 256MB")
	}
	if strings.TrimSpace(c.MaxDuration) == "" {
		configured.MaxDuration = policy.MaxDuration
	}
	if configured.MaxDuration < minDuration {
		return eventjournal.Policy{}, errors.New("retention.max_duration must be at least 1d")
	}
	return configured, nil
}

type DeadlockInfoConfig struct {
	Disabled      bool             `yaml:"disabled"               json:"disabled"`
	Timeout       confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
	SessionName   string           `yaml:"session_name,omitempty" json:"session_name,omitempty"`
	UseRingBuffer bool             `yaml:"use_ring_buffer"        json:"use_ring_buffer"`
}

type ErrorInfoConfig struct {
	Disabled      bool             `yaml:"disabled"               json:"disabled"`
	Timeout       confopt.Duration `yaml:"timeout,omitempty"      json:"timeout"`
	SessionName   string           `yaml:"session_name,omitempty" json:"session_name,omitempty"`
	UseRingBuffer bool             `yaml:"use_ring_buffer"        json:"use_ring_buffer"`
}

// Function timeouts default independently of the metrics timeout: a slow diagnostic query
// must not inherit a budget tuned for lightweight metric collection.
const defaultFunctionTimeout = 30 * time.Second

const (
	defaultQueryLimit           = 500
	defaultTopQueriesWindowDays = 7
)

// DefaultFunctionsConfig returns the values that a new job starts with. The configuration form shows them.
func DefaultFunctionsConfig() FunctionsConfig {
	return FunctionsConfig{
		TopQueries: TopQueriesConfig{
			Limit:          defaultQueryLimit,
			TimeWindowDays: defaultTopQueriesWindowDays,
		},
		QueryHistory: QueryHistoryConfig{
			Limit: defaultQueryLimit,
		},
		PlanHistory: PlanHistoryConfig{
			Limit: defaultQueryLimit,
		},
		SessionHistory: defaultSessionHistoryConfig(),
	}
}

func newFunctionTimeout(option string, configured confopt.Duration) functionTimeout {
	if configured == 0 {
		return functionTimeout{
			option: option,
			value:  defaultFunctionTimeout,
		}
	}
	return functionTimeout{
		option: option,
		value:  configured.Duration(),
	}
}

func (c FunctionsConfig) topQueriesTimeout() functionTimeout {
	return newFunctionTimeout("top_queries", c.TopQueries.Timeout)
}

func (c FunctionsConfig) topQueriesLimit() int {
	if c.TopQueries.Limit <= 0 {
		return defaultQueryLimit
	}
	return c.TopQueries.Limit
}

func (c FunctionsConfig) topQueriesTimeWindowDays() int {
	if c.TopQueries.TimeWindowDays == -1 {
		return 0 // -1 means "query all history"
	}
	if c.TopQueries.TimeWindowDays <= 0 {
		return defaultTopQueriesWindowDays
	}
	return c.TopQueries.TimeWindowDays
}

func (c FunctionsConfig) queryHistoryTimeout() functionTimeout {
	return newFunctionTimeout("query_history", c.QueryHistory.Timeout)
}

func (c FunctionsConfig) queryHistoryLimit() int {
	if c.QueryHistory.Limit <= 0 {
		return defaultQueryLimit
	}
	return c.QueryHistory.Limit
}

func (c FunctionsConfig) queryPlanTimeout() functionTimeout {
	return newFunctionTimeout("query_plan", c.QueryPlan.Timeout)
}

func (c FunctionsConfig) planHistoryTimeout() functionTimeout {
	return newFunctionTimeout("plan_history", c.PlanHistory.Timeout)
}

func (c FunctionsConfig) planHistoryLimit() int {
	if c.PlanHistory.Limit <= 0 {
		return defaultQueryLimit
	}
	return c.PlanHistory.Limit
}

func (c FunctionsConfig) runningQueriesTimeout() functionTimeout {
	return newFunctionTimeout("running_queries", c.RunningQueries.Timeout)
}

func (c FunctionsConfig) deadlockInfoTimeout() functionTimeout {
	return newFunctionTimeout("deadlock_info", c.DeadlockInfo.Timeout)
}

func (c FunctionsConfig) deadlockInfoSessionName() string {
	return cmp.Or(strings.TrimSpace(c.DeadlockInfo.SessionName), "netdata_deadlocks")
}

func (c FunctionsConfig) errorInfoTimeout() functionTimeout {
	return newFunctionTimeout("error_info", c.ErrorInfo.Timeout)
}

func (c FunctionsConfig) errorInfoSessionName() string {
	if strings.TrimSpace(c.ErrorInfo.SessionName) == "" {
		return "netdata_errors"
	}
	return c.ErrorInfo.SessionName
}
