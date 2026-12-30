// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
)

func TestHistoryServerSelection(t *testing.T) {
	store := sessionhistorytest.Run(t)
	handler := NewHistoryHandler(store).(funcapi.RawMethodHandler)
	for _, method := range HistoryMethods(store.Available) {
		response := handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method: method.ID,
			Info:   true,
		})
		assert.Equal(t, 503, response.Status, "%s without any history", method.ID)
		assert.Contains(t, response.Message, "functions.session_history.enabled")
	}

	now := time.Now()
	for _, job := range []string{"prod", "dev"} {
		recorder, err := store.Record(t.Context(), job, sessionhistory.DefaultPolicy())
		require.NoError(t, err)
		require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
			ID:              job,
			Source:          sessionhistory.SourceAgent,
			Time:            now.Add(-time.Minute),
			ServerTime:      now.Add(-time.Minute),
			Sessions:        2,
			Interval:        10 * time.Second,
			BlockedSessions: 1,
			Heads:           1,
		}, []sessionhistory.Session{{
			ID:              51,
			LoginTime:       now,
			Head:            sessionhistory.HeadSession,
			Role:            sessionhistory.RoleRootBlocker,
			Application:     "app of " + job,
			BlockedSessions: 1,
			Request:         &sessionhistory.Request{},
		}}))
	}
	for _, method := range HistoryMethods(store.Available) {
		t.Run(method.ID, func(t *testing.T) {
			applications := func(req funcapi.RawMethodRequest) (int, string) {
				req.Method = method.ID
				response := handler.HandleRaw(t.Context(), req)
				body := response.RawResponse
				status := response.Status
				if body != nil {
					encoded, err := json.Marshal(body)
					require.NoError(t, err)
					return body["status"].(int), string(encoded)
				}
				encoded, err := json.Marshal([]any{response.Data, response.Message})
				require.NoError(t, err)
				return status, string(encoded)
			}
			for name, test := range map[string]struct {
				req        funcapi.RawMethodRequest
				wantStatus int
				want       string
				wantNot    string
			}{
				"a selection": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"after":-600,"before":0,"selections":{"server":["prod"]}}`),
					},
					wantStatus: 200,
					want:       "app of prod",
					wantNot:    "app of dev",
				},
				"an argument": {
					req: funcapi.RawMethodRequest{
						Args:    []string{"server:prod"},
						Payload: []byte(`{"after":-600}`),
					},
					wantStatus: 200,
					want:       "app of prod",
					wantNot:    "app of dev",
				},
				"no selection yet": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"after":-600,"before":0,"selections":{}}`),
					},
					wantStatus: 200,
					want:       "app of dev",
					wantNot:    "app of prod",
				},
				"no payload": {
					wantStatus: 200,
					want:       "app of dev",
					wantNot:    "app of prod",
				},
				"a job without history": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"selections":{"server":["gone"]}}`),
					},
					wantStatus: 404,
					want:       "gone",
				},
				"two selections": {
					req: funcapi.RawMethodRequest{
						Payload: []byte(`{"selections":{"server":["dev","prod"]}}`),
					},
					wantStatus: 400,
					want:       "one string value",
				},
			} {
				status, body := applications(test.req)
				assert.Equal(t, test.wantStatus, status, name)
				assert.Contains(t, body, test.want, name)
				if test.wantNot != "" {
					assert.NotContains(t, body, test.wantNot, name)
				}
			}
		})
	}
}
