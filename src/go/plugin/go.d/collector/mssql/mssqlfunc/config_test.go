// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/stretchr/testify/assert"
)

func TestConfig_FunctionTimeouts(t *testing.T) {
	cfg := FunctionsConfig{}
	assert.Equal(t, 30*time.Second, cfg.topQueriesTimeout().value)
	assert.Equal(t, 30*time.Second, cfg.deadlockInfoTimeout().value)
	assert.Equal(t, 30*time.Second, cfg.errorInfoTimeout().value)
	assert.Equal(t, 30*time.Second, cfg.runningQueriesTimeout().value)
	cfg.TopQueries.Timeout = confopt.Duration(11 * time.Second)
	cfg.DeadlockInfo.Timeout = confopt.Duration(12 * time.Second)
	cfg.ErrorInfo.Timeout = confopt.Duration(13 * time.Second)
	cfg.RunningQueries.Timeout = confopt.Duration(14 * time.Second)
	assert.Equal(t, 11*time.Second, cfg.topQueriesTimeout().value)
	assert.Equal(t, 12*time.Second, cfg.deadlockInfoTimeout().value)
	assert.Equal(t, 13*time.Second, cfg.errorInfoTimeout().value)
	assert.Equal(t, 14*time.Second, cfg.runningQueriesTimeout().value)
}

func TestConfig_FunctionsDisabledDefaults(t *testing.T) {
	cfg := FunctionsConfig{}
	assert.False(t, cfg.DeadlockInfo.Disabled, "deadlock_info should be enabled by default")
	assert.False(t, cfg.ErrorInfo.Disabled, "error_info should be enabled by default")
	assert.False(t, cfg.TopQueries.Disabled, "top_queries should be enabled by default")
	assert.False(t, cfg.RunningQueries.Disabled, "running_queries should be enabled by default")
}

func TestConfig_EventSessionNames(t *testing.T) {
	tests := map[string]struct {
		configured   string
		wantDeadlock string
		wantError    string
	}{
		"not set":         {wantDeadlock: "netdata_deadlocks", wantError: "netdata_errors"},
		"only spaces":     {configured: "  ", wantDeadlock: "netdata_deadlocks", wantError: "netdata_errors"},
		"set":             {configured: "custom", wantDeadlock: "custom", wantError: "custom"},
		"set with spaces": {configured: " custom ", wantDeadlock: "custom", wantError: "custom"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := FunctionsConfig{
				DeadlockInfo: DeadlockInfoConfig{
					SessionName: tc.configured,
				},
				ErrorInfo: ErrorInfoConfig{
					SessionName: tc.configured,
				},
			}
			assert.Equal(t, tc.wantDeadlock, cfg.deadlockInfoSessionName())
			assert.Equal(t, tc.wantError, cfg.errorInfoSessionName())
		})
	}
}
