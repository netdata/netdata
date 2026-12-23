// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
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
			assert.Equal(t, true, params[0].(map[string]any)["unset_on_not_found"], name)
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

	t.Run("page across a recovered sample", func(t *testing.T) {
		payload := strings.Replace(window(0, 200, ""), `"last":100`, `"last":2`, 1)
		var all []string
		var anchor uint64
		for range 6 {
			page := payload
			if anchor > 0 {
				page = fmt.Sprintf(`{"anchor":%d,"data_only":true,%s`, anchor, payload[1:])
			}
			body := call(t, page)
			echo := body["_request"].(map[string]any)
			assert.NotContains(t, echo["selections"], sessionhistory.FieldSampleID)
			rows := body["data"].([]any)
			if len(rows) == 0 {
				break
			}
			all = append(all, messages(body)...)
			column := body["columns"].(map[string]any)["journal_timestamp"].(map[string]any)
			i := int(column["index"].(float64))
			next := uint64(rows[len(rows)-1].([]any)[i].(float64))
			require.NotEqual(t, anchor, next)
			anchor = next
		}
		assert.Equal(t, messages(call(t, window(0, 200, ""))), all)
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
		assert.Contains(t, message["description"], "Some lock wait reports may be missing")
		assert.Contains(t, message["description"], "estimated wait threshold 40s")
		assert.Equal(t, "OK", call(t, window(5, 10, ""))["message"], "nothing is missing")
	})
}

// prefixEncoder writes a journal as it can look after a crash, including a session without its marker.
type prefixEncoder struct{ at time.Time }

func (p prefixEncoder) Encode(event string, fields *eventjournal.Fields) error {
	fields.SetTimestamp(p.at.UnixMicro(), 0)
	fields.AddInt("_SOURCE_REALTIME_TIMESTAMP", p.at.UnixMicro())
	fields.AddString(sessionhistory.FieldMessage, event)
	id, kind := "saved", sessionhistory.EventSession
	switch event {
	case "marker", "malformed":
		kind = sessionhistory.EventSample
		if event == "malformed" {
			fields.AddString(sessionhistory.FieldSessions, "bad count")
		}
	case "interrupted":
		id = "orphan"
		fields.AddString(sessionhistory.FieldQuery, "unfinished statement")
	}
	if kind == sessionhistory.EventSession {
		fields.AddString(sessionhistory.FieldRole, sessionhistory.RoleRunning)
	}
	fields.AddString(sessionhistory.FieldSource, sessionhistory.SourceAgent)
	fields.AddString(sessionhistory.FieldSampleID, id)
	fields.AddString(sessionhistory.FieldEvent, kind)
	return nil
}

func TestSessionHistory_InterruptedSample(t *testing.T) {
	root, state := t.TempDir(), t.TempDir()
	identity := eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: state,
		}
	})
	host, err := identity.Fresh()
	require.NoError(t, err)
	dir := filepath.Join(root, "lab")
	appendRows := func(rows ...string) {
		t.Helper()
		writer, err := eventjournal.OpenWriter(t.Context(), eventjournal.WriterConfig[string]{
			Dir:                 dir,
			Source:              "session-history",
			Host:                host,
			Policy:              sessionhistory.DefaultPolicy(),
			UniqueOwnerRealtime: true,
			Encoder: prefixEncoder{
				at: time.Now().Add(-time.Minute),
			},
		})
		require.NoError(t, err)
		require.NoError(t, writer.Start())
		for _, row := range rows {
			require.NoError(t, writer.Write(row))
		}
		require.NoError(t, writer.Close())
	}
	appendRows("committed", "marker", "interrupted")
	handler := NewHistoryHandler(sessionhistory.NewStore(root, identity)).(funcapi.RawMethodHandler)
	call := func(fields string) *funcapi.FunctionResponse {
		return handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method:  sessionHistoryMethodID,
			Payload: []byte(`{"after":-300,"before":0,"last":2,` + fields + `}`),
		})
	}
	for name, test := range map[string]struct {
		fields string
		want   int
	}{
		"first page":      {`"selections":{}`, 2},
		"sessions only":   {`"selections":{"MSSQL_ROLE":["running"]}`, 1},
		"explicit sample": {`"selections":{"MSSQL_SAMPLE_ID":["orphan"]}`, 0},
		"search":          {`"query":"interrupted"`, 0},
		"data only":       {`"data_only":true`, 2},
	} {
		t.Run(name, func(t *testing.T) {
			resp := call(test.fields)
			raw := resp.RawResponse
			require.NotNil(t, raw, resp.Message)
			require.Equal(t, 200, raw["status"])
			assert.Len(t, raw["data"], test.want)
			assert.NotContains(t, fmt.Sprint(raw["data"]), "interrupted")
			if items, ok := raw["items"].(map[string]any); ok {
				assert.EqualValues(t, test.want, items["matched"])
			}
			assert.NotContains(t, raw, "last_modified", "terminal readers cannot confirm a writer checkpoint")
			assert.Equal(t, false, raw["pagination"].(map[string]any)["enabled"])
		})
	}
	assert.Equal(t, 503, call(`"anchor":1`).Status)
	t.Run("discovery by payload", func(t *testing.T) {
		resp := call(`"info":true`)
		require.NotNil(t, resp.RawResponse, resp.Message)
		assert.NotContains(t, resp.RawResponse, "data")
		assert.Contains(t, resp.RawResponse, "required_params")
		info := handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
			Method: blockingHistoryMethodID, Payload: []byte(`{"info":true}`),
		})
		require.Equal(t, 200, info.Status)
		assert.Nil(t, info.Data)
		assert.NotEmpty(t, info.RequiredParams)
	})
	for name, field := range map[string]string{"sample": "MSSQL_SAMPLE_ID", "statement": "MSSQL_QUERY"} {
		t.Run(name+" facet and histogram", func(t *testing.T) {
			resp := call(fmt.Sprintf(`"facets":["%[1]s"],"histogram":"%[1]s","selections":{"MSSQL_ROLE":["running"]}`, field))
			raw := resp.RawResponse
			require.NotNil(t, raw, resp.Message)
			require.Equal(t, 200, raw["status"])
			require.Len(t, raw["data"], 1)
			for _, key := range []string{"facets", "histogram"} {
				encoded, err := json.Marshal(raw[key])
				require.NoError(t, err)
				assert.False(t, bytes.Contains(encoded, []byte("orphan")), key)
				assert.False(t, bytes.Contains(encoded, []byte("unfinished statement")), key)
				if field == sessionhistory.FieldSampleID {
					assert.True(t, bytes.Contains(encoded, []byte("saved")), key)
				}
			}
		})
	}
	appendRows("malformed")
	assert.Equal(t, 503, call(`"selections":{}`).Status, "a coverage error must not return apparently complete data")
}

func TestSessionHistory_CheckpointFailure(t *testing.T) {
	store := sessionhistorytest.Run(t)
	recorder, err := store.Record(t.Context(), "prod", sessionhistory.DefaultPolicy())
	require.NoError(t, err)
	defer recorder.Release()
	require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
		ID:     "valid",
		Source: sessionhistory.SourceAgent,
		Time:   time.Now().Add(-time.Minute),
	}, nil))
	require.NoError(t, recorder.Flush(t.Context()))
	// The invalid timestamp ends the writer. Previously the handler returned the old data with a cursor.
	require.NoError(t, recorder.AddSample(t.Context(), sessionhistory.Sample{
		Time: time.Unix(-1, 0),
	}, nil))
	resp := NewHistoryHandler(store).(funcapi.RawMethodHandler).HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method:  sessionHistoryMethodID,
		Payload: []byte(`{"after":-300}`),
	})
	assert.Equal(t, 503, resp.Status)
	assert.Nil(t, resp.RawResponse)
}
