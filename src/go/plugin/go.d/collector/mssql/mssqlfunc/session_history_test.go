// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

func TestSessionHistory(t *testing.T) {
	store := sessionhistorytest.Run(t)
	recorder, err := store.Record(t.Context(), "prod", sessionhistory.DefaultPolicy())
	require.NoError(t, err)
	start := time.Now().Add(-30 * time.Minute).Truncate(time.Second)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	sample := func(source, id string, seconds int, sessions ...sessionhistory.Session) {
		require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
			ID:       id,
			Source:   source,
			Time:     at(seconds),
			Interval: 10 * time.Second,
			Server: sessionhistory.Server{
				Name:  "sql",
				Start: "2026-12-01T08:00:00.000",
			},
			ServerTime: at(seconds),
			Sessions:   len(sessions),
			Threshold: sessionhistory.Threshold{
				Duration: 20 * time.Second,
				Known:    true,
			},
		}, sessions))
	}
	full := sessionhistory.Session{
		ID:            52,
		LoginTime:     start,
		Role:          sessionhistory.RoleBlocked,
		Head:          sessionhistory.HeadCircle,
		Application:   "orders",
		Host:          "web",
		Login:         "shop",
		ClientAddress: "192.0.2.1",
		Database:      "sales",
		Status:        "suspended",
		Command:       "UPDATE",
		WaitType:      "LCK_M_X",
		WaitCategory:  "Lock",
		WaitTime:      time.Second,
		WaitResource:  "KEY: 5:1",
		BlockedBy:     "51",
		Root: &sessionhistory.Root{
			Session:     51,
			Application: "report",
			Host:        "bi",
			Login:       "analyst",
		},
		BlockedSessions: 1,
		LongestWait:     time.Second,
		Duration:        time.Second,
		Request: &sessionhistory.Request{
			Start:        start,
			CPUTime:      time.Second,
			LogicalReads: 1,
			Writes:       1,
		},
		OpenTransactions: 1,
		TransactionID:    1,
		TransactionStart: start,
		IsolationLevel:   "Read Committed",
		Query:            "UPDATE t SET v = 1",
		QueryHash:        "0x01",
	}
	running := sessionhistory.Session{
		ID:      60,
		Role:    sessionhistory.RoleRunning,
		Request: &sessionhistory.Request{},
		Command: "SELECT",
	}
	sample(sessionhistory.SourceAgent, "1", 10, full, running)
	sample(sessionhistory.SourceAgent, "3", 100, running)
	require.NoError(t, recorder.AddFailure(t.Context(), sessionhistory.Failure{
		Time:        at(20),
		Reason:      "the login has no permission",
		ErrorNumber: 300,
	}))
	gap := sessionhistory.Gap{
		Time:       at(100),
		From:       at(10),
		To:         at(90),
		ServerFrom: at(10),
		ServerTo:   at(90),
		Result:     sessionhistory.GapPartial,
		FilledTo:   at(60),
		Samples:    1,
		MinWait:    40 * time.Second,
		Reason:     "the read took too long",
	}
	sample(sessionhistory.SourceReport, gap.SampleIDPrefix()+"2", 50, full)
	require.NoError(t, recorder.AddGap(t.Context(), gap))

	call := func(t *testing.T, payload string) map[string]any {
		t.Helper()
		response := NewHistoryHandler(store).(funcapi.RawMethodHandler).HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method:  sessionHistoryMethodID,
			Info:    payload == "",
			Payload: []byte(payload),
		})
		require.NotNil(t, response.RawResponse, response.Message)
		// As the dashboard gets it.
		encoded, err := json.Marshal(response.RawResponse)
		require.NoError(t, err)
		var body map[string]any
		require.NoError(t, json.Unmarshal(encoded, &body))
		require.EqualValues(t, 200, body["status"], body["errorMessage"])
		return body
	}
	window := func(from, to int, more string) string {
		return fmt.Sprintf(
			`{"after":%d,"before":%d,"last":100,"selections":{"server":["prod"]%s}}`,
			at(from).Unix(),
			at(to).Unix(),
			more,
		)
	}
	messages := func(body map[string]any) []string {
		index := int(body["columns"].(map[string]any)["MESSAGE"].(map[string]any)["index"].(float64))
		out := make([]string, 0)
		for _, row := range body["data"].([]any) {
			out = append(out, row.([]any)[index].(string))
		}
		return out
	}

	t.Run("selector", func(t *testing.T) {
		for name, body := range map[string]map[string]any{
			"info": call(t, ""),
			"data": call(t, window(0, 200, "")),
		} {
			params := body["required_params"].([]any)
			require.Len(t, params, 1, name)
			assert.Equal(t, paramServer, params[0].(map[string]any)["id"], name)
			assert.Contains(t, body["accepted_params"], paramServer, name)
			assert.NotContains(t, body["accepted_params"], paramJournalSources, name)
			assert.Contains(t, body["accepted_params"], "after", name)
		}
	})

	t.Run("rows at the time they are about", func(t *testing.T) {
		blocked := "Session 52 waits 1s for 51"
		assert.Equal(t, []string{"1 sessions, 0 blocked", blocked}, messages(call(t, window(45, 55, ""))))
		all := messages(call(t, window(0, 200, "")))
		require.Len(t, all, 9)
		assert.Equal(t, 2, strings.Count(strings.Join(all, "\n"), blocked))
	})

	t.Run("filter", func(t *testing.T) {
		assert.Equal(
			t,
			[]string{"Session 60 runs SELECT", "Session 60 runs SELECT"},
			messages(call(t, window(0, 200, `,"MSSQL_ROLE":["running"]`))),
		)
	})

	t.Run("every field has a name", func(t *testing.T) {
		columns := call(t, window(0, 200, ""))["columns"].(map[string]any)
		named := 0
		for key, column := range columns {
			if strings.HasPrefix(key, "MSSQL_") {
				named++
				assert.NotContains(t, column.(map[string]any)["name"], "MSSQL_", key)
			}
		}
		assert.Equal(t, len(sessionHistoryFieldNames)-1, named, "a field that is never written")
	})

	t.Run("times without samples", func(t *testing.T) {
		message := call(t, window(0, 100, `,"MSSQL_ROLE":["root blocker"]`))["message"].(map[string]any)
		assert.Contains(t, message["description"], "Every lock wait of 40s or longer is in the history up to")
		assert.Equal(t, "OK", call(t, window(5, 10, ""))["message"], "nothing is missing")
	})
}
