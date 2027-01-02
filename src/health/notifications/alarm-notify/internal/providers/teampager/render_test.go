// SPDX-License-Identifier: GPL-3.0-or-later

package teampager

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/src/health/notifications/alarm-notify/internal/testutil"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRenderIncidentEvents(t *testing.T) {
	for name, test := range map[string]struct{ status, previous, teampagerStatus string }{
		"warning":  {"WARNING", "CLEAR", "firing"},
		"critical": {"CRITICAL", "WARNING", "firing"},
		"clear":    {"CLEAR", "CRITICAL", "resolved"},
	} {
		t.Run(name, func(t *testing.T) {
			event := testutil.ExpectedEvent()
			event.Status, event.PreviousStatus = test.status, test.previous
			event.URL = "https://example.com/alert?id=1&view=chart#details"
			fixture, err := os.ReadFile(filepath.Join("testdata", "teampager-full.json"))
			require.NoError(t, err)
			want := strings.ReplaceAll(string(fixture), "CLEAR → WARNING", test.previous+" → "+test.status)
			want = strings.ReplaceAll(want, "WARNING:", test.status+":")
			want = strings.ReplaceAll(want, `"firing"`, `"`+test.teampagerStatus+`"`)
			got, err := json.Marshal(renderTeamPager(event))
			require.NoError(t, err)
			assert.JSONEq(t, want, string(got))
		})
	}
}

func TestDedupKey(t *testing.T) {
	long := strings.Repeat("x", 249)
	for name, test := range map[string]struct{ id, want string }{
		"plain":           {id: "incident", want: "netdata-incident"},
		"longest kept":    {id: long[:248], want: "netdata-" + long[:248]},
		"too long":        {id: long},
		"control":         {id: "incident\x01"},
		"trailing spaces": {id: "incident "},
	} {
		t.Run(name, func(t *testing.T) {
			got := dedupKey(test.id)
			if test.want != "" {
				assert.Equal(t, test.want, got)
				return
			}
			assert.Regexp(t, "^netdata-[0-9a-f]{64}$", got)
			assert.Equal(t, got, dedupKey(test.id))
			assert.NotEqual(t, got, dedupKey(test.id+"x"))
		})
	}
}

func TestSend(t *testing.T) {
	for name, test := range map[string]struct {
		code int
		err  string
	}{
		"accepted":     {code: http.StatusAccepted},
		"ok":           {code: http.StatusOK},
		"unauthorized": {code: http.StatusUnauthorized, err: "teampager returned HTTP 401"},
		"server error": {code: http.StatusInternalServerError, err: "teampager returned HTTP 500"},
	} {
		t.Run(name, func(t *testing.T) {
			var method, path, query, key, contentType string
			var body map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				method, path, query = r.Method, r.URL.Path, r.URL.RawQuery
				key, contentType = r.Header.Get("X-Webhook-Key"), r.Header.Get("Content-Type")
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &body)
				w.WriteHeader(test.code)
			}))
			defer server.Close()
			sender, err := New(Config{URL: server.URL + "/webhooks/org?scheduleId=board", WebhookKey: "synthetic-key"}, server.Client())
			require.NoError(t, err)
			event := testutil.ExpectedEvent()
			event.Status = "CLEAR"
			err = sender.Send(context.Background(), event)
			if test.err != "" {
				require.EqualError(t, err, test.err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, http.MethodPost, method)
			assert.Equal(t, "/webhooks/org", path)
			assert.Equal(t, "scheduleId=board", query)
			assert.Equal(t, "synthetic-key", key)
			assert.Contains(t, contentType, "application/json")
			assert.Equal(t, "netdata-test-incident", body["dedupKey"])
			assert.Equal(t, "resolved", body["status"])
		})
	}
}
