// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func TestCollector_TopQueries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "value", r.Header.Get("X-Test"))
		switch r.URL.Path {
		case "/query/service":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
			assert.Contains(t, r.FormValue("statement"), "system:completed_requests")
			_, _ = w.Write([]byte(`{"status":"success","results":[
                {"requestId":"fast","elapsedTime":"1ms"},
                {"requestId":"slow","elapsedTime":"2ms"}
            ]}`))
		case "/pools/default/buckets":
			assert.Empty(t, r.Header.Get("Content-Type"), "query header leaked to the bucket scrape")
			_, _ = w.Write([]byte(`[{"name":"app","basicStats":{"itemCount":1}}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	creator := collectorapi.DefaultRegistry["couchbase"]
	c := creator.CreateV2().(*Collector)
	c.URL = srv.URL
	c.Headers = map[string]string{"X-Test": "value"}
	c.Functions.TopQueries.Limit = 1
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())

	handler := creator.MethodHandler(testJob{
		c: c,
	})
	require.NotNil(t, handler)
	resp := handler.Handle(t.Context(), "top-queries", nil)
	require.Equal(t, 200, resp.Status, resp.Message)
	rows, ok := resp.Data.([][]any)
	require.True(t, ok)
	require.Len(t, rows, 1)
	assert.Equal(t, "slow", rows[0][0])
	require.NoError(t, collectCycle(t.Context(), c))
}

func TestFuncDeps_QueryErrors(t *testing.T) {
	tests := map[string]struct {
		status      int
		contentType string
		body        string

		wantMessage string
	}{
		"statement fails": {
			status:      http.StatusUnauthorized,
			contentType: "application/json; version=8.0.2-N1QL",
			body:        `{"status":"fatal","errors":[{"code":13014,"msg":"User does not have credentials to run queries."}]}`,
			wantMessage: "returned HTTP status code: 401 (User does not have credentials to run queries.)",
		},
		"HTML reply of a proxy": {
			status:      http.StatusBadGateway,
			contentType: "text/html",
			body:        "<html>Bad Gateway</html>",
			wantMessage: "returned HTTP status code: 502",
		},
		"JSON reply of a proxy": {
			status:      http.StatusServiceUnavailable,
			contentType: "application/json",
			body:        `{"message":"upstream unavailable"}`,
			wantMessage: "returned HTTP status code: 503",
		},
		"truncated JSON reply": {
			status:      http.StatusInternalServerError,
			contentType: "application/json",
			body:        `{"errors":[`,
			wantMessage: "returned HTTP status code: 500",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", test.contentType)
				w.WriteHeader(test.status)
				_, _ = w.Write([]byte(test.body))
			}))
			defer srv.Close()
			c := New()
			c.URL = srv.URL
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())

			resp := c.funcRouter.Handle(t.Context(), "top-queries", nil)

			assert.Equal(t, 500, resp.Status)
			assert.Contains(t, resp.Message, test.wantMessage)
		})
	}
}

func TestFuncDeps_QueryServiceURL(t *testing.T) {
	tests := map[string]struct {
		url      string
		queryURL string

		wantURL   string
		wantError bool
	}{
		"management port": {
			url:     "http://192.0.2.1:8091/ui/index.html",
			wantURL: "http://192.0.2.1:8093/query/service",
		},
		"no port": {
			url:     "http://couchbase.example.com",
			wantURL: "http://couchbase.example.com:8093/query/service",
		},
		"no port with TLS": {
			url:     "https://couchbase.example.com",
			wantURL: "https://couchbase.example.com:18093/query/service",
		},
		"TLS management port": {
			url:     "https://192.0.2.1:18091",
			wantURL: "https://192.0.2.1:18093/query/service",
		},
		"other port": {
			url:     "http://192.0.2.1:9000",
			wantURL: "http://192.0.2.1:9000/query/service",
		},
		"query URL": {
			url:      "http://192.0.2.1:8091",
			queryURL: "https://203.0.113.1:18093/base",
			wantURL:  "https://203.0.113.1:18093/base/query/service",
		},
		"invalid query URL": {
			url:       "http://192.0.2.1:8091",
			queryURL:  "203.0.113.1:18093",
			wantError: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			deps := funcDeps{
				request: web.RequestConfig{
					URL: test.url,
				},
				queryURL: test.queryURL,
			}

			req, err := deps.newQueryRequest(t.Context(), "SELECT 1")

			if test.wantError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantURL, req.URL.String())
		})
	}
}

type testJob struct {
	collectorapi.RuntimeJob
	c *Collector
}

func (j testJob) Collector() any { return j.c }
