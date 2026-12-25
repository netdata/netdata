// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func TestCollector_TopQueries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		assert.True(t, ok && user == "netdata" && pass == "secret", "job credentials")
		assert.Equal(t, "/es/_tasks", r.URL.Path)
		assert.Equal(t, "*search", r.URL.Query().Get("actions"))
		assert.Equal(t, "true", r.URL.Query().Get("detailed"))
		_, _ = w.Write([]byte(`{"nodes":{"n":{"name":"node","tasks":{
			"n:1":{"running_time_in_nanos":1000000},
			"n:2":{"running_time_in_nanos":2000000}
		}}}}`))
	}))
	defer srv.Close()
	creator := collectorapi.DefaultRegistry["elasticsearch"]
	c := creator.CreateV2().(*Collector)
	c.URL = srv.URL + "/es"
	c.Username = "netdata"
	c.Password = "secret"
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
	assert.Equal(t, "n:2", rows[0][0])
}

type testJob struct {
	collectorapi.RuntimeJob
	c *Collector
}

func (j testJob) Collector() any { return j.c }
