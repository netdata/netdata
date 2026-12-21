// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearchfunc

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func TestElasticsearchMethods(t *testing.T) {
	methods := Methods()

	require.Len(t, methods, 1)
	assert.Equal(t, "top-queries", methods[0].ID)
	assert.Equal(t, "Top Queries", methods[0].Name)
	require.Len(t, methods[0].RequiredParams, 1)
	param := methods[0].RequiredParams[0]
	assert.Equal(t, "__sort", param.ID)
	assert.NotEmpty(t, param.Options)
}

func TestTopQueriesColumns_HasRequiredColumns(t *testing.T) {
	required := []string{"taskId", "description", "runningTime"}

	f := &funcTopQueries{}
	cs := f.columnSet(topQueriesColumns)
	for _, id := range required {
		assert.True(t, cs.ContainsColumn(id), "column %s should be defined", id)
	}
}

func TestFuncTopQueries_MapSortColumn(t *testing.T) {
	tests := map[string]struct {
		input    string
		expected string
	}{
		"runningTime": {input: "runningTime", expected: "runningTime"},
		"startTime":   {input: "startTime", expected: "startTime"},
		"taskId":      {input: "taskId", expected: "taskId"},
		"invalid":     {input: "bad", expected: "runningTime"},
	}

	f := &funcTopQueries{}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.expected, f.mapSortColumn(tc.input))
		})
	}
}

type testDeps struct {
	client   *http.Client
	url      string
	disabled bool
}

func (d testDeps) HTTPClient() *http.Client         { return d.client }
func (d testDeps) RequestConfig() web.RequestConfig { return web.RequestConfig{URL: d.url} }
func (d testDeps) TopQueriesEnabled() bool          { return !d.disabled }
func (d testDeps) TopQueriesLimit() int             { return 1 }
func (d testDeps) TopQueriesTimeout() time.Duration { return time.Second }

func TestTopQueries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/prefix/_tasks", r.URL.Path)
		assert.Equal(t, "*search", r.URL.Query().Get("actions"))
		assert.Equal(t, "true", r.URL.Query().Get("detailed"))
		_, _ = w.Write([]byte(`{"nodes":{"n":{"name":"node","tasks":{
 "n:2":{"running_time_in_nanos":2500000,"start_time_in_millis":1000},
 "n:10":{"running_time_in_nanos":1000000,"start_time_in_millis":2000}
 }}}}`))
	}))
	t.Cleanup(srv.Close)
	deps := testDeps{client: srv.Client(), url: srv.URL + "/prefix"}
	h := New(deps)
	params, err := h.MethodParams(t.Context(), "top-queries")
	require.NoError(t, err)
	for sort, want := range map[string]struct {
		task string
		ms   float64
	}{
		"runningTime": {"n:2", 2.5},
		"taskId":      {"n:10", 1},
		"startTime":   {"n:10", 1},
	} {
		t.Run(sort, func(t *testing.T) {
			resolved := funcapi.ResolveParams(params, map[string][]string{"__sort": {sort}})
			resp := h.Handle(t.Context(), "top-queries", resolved)
			require.Equal(t, 200, resp.Status)
			rows := resp.Data.([][]any)
			require.Len(t, rows, 1)
			for key, value := range map[string]any{"taskId": want.task, "node": "n", "nodeName": "node", "runningTime": want.ms} {
				col := resp.Columns[key].(map[string]any)
				assert.Equal(t, value, rows[0][col["index"].(int)])
			}
		})
	}
	deps.disabled = true
	disabled := New(deps)
	_, err = disabled.MethodParams(t.Context(), "top-queries")
	require.Error(t, err)
	assert.Equal(t, 503, disabled.Handle(t.Context(), "top-queries", nil).Status)
	assert.Equal(t, 404, h.Handle(t.Context(), "unknown", nil).Status)
}
