// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

// The Functions over the history answer without a job, which owns every connection to SQL Server. So they work while the
// server is down, and never add load to it.
func TestHistoryFunctions_WithoutJob(t *testing.T) {
	history := sessionhistorytest.Run(t)
	recorder, err := history.Record(t.Context(), "local", sessionhistory.DefaultPolicy())
	require.NoError(t, err)
	now := time.Now()
	require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
		ID:         "1",
		Source:     sessionhistory.SourceAgent,
		Time:       now,
		ServerTime: now,
		Interval:   10 * time.Second,
		Sessions:   1,
	}, []sessionhistory.Session{{
		ID:      51,
		Role:    sessionhistory.RoleRunning,
		Request: &sessionhistory.Request{},
	}}))

	creator := Creator(history)
	handler, ok := creator.MethodHandler(nil).(funcapi.RawMethodHandler)
	require.True(t, ok)
	functions := make(map[string]int)
	for _, function := range creator.AgentFunctions() {
		response := handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method:  function.ID,
			Payload: []byte(`{"after":-600}`),
		})
		functions[function.ID] = response.Status
		if response.RawResponse != nil {
			functions[function.ID] = response.RawResponse["status"].(int)
		}
	}
	assert.Equal(t, map[string]int{
		"query-waits":      200,
		"blocking-history": 200,
		"session-history":  200,
	}, functions)
}
