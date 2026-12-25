// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"default config": {},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: "config validation: 'url' not set",
		},
		"URL without scheme": {
			prepare: func(c *Collector) { c.URL = "127.0.0.1:24220" },
			wantErr: "config validation: the URL cannot be parsed",
		},
		"invalid plugin pattern": {
			prepare: func(c *Collector) { c.PermitPlugin = `bad\` },
			wantErr: "init permit_plugin_id",
		},
		"missing TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	plugins := string(readFile(t, "testdata/plugins.json"))

	tests := map[string]struct {
		response     string
		permitPlugin string
		want         map[string]float64
	}{
		"all plugins": {
			response: plugins,
			want: map[string]float64{
				`retry_count{plugin_id="output_stdout"}`:          0,
				`retry_count{plugin_id="output_td"}`:              0,
				`buffer_queue_length{plugin_id="output_td"}`:      0,
				`buffer_total_queued_size{plugin_id="output_td"}`: 0,
			},
		},
		"plugins selected by ID": {
			response:     plugins,
			permitPlugin: "!output_td output_*",
			want:         map[string]float64{`retry_count{plugin_id="output_stdout"}`: 0},
		},
		"only the reported metrics": {
			response: `{"plugins": [
				{"plugin_id": "buffer", "retry_count": null, "buffer_queue_length": 3, "buffer_total_queued_size": 165},
				{"plugin_id": "object:960", "retry_count": 7},
				{"plugin_id": "input", "retry_count": null},
				{"plugin_id": " ", "retry_count": 1}
			]}`,
			want: map[string]float64{
				`retry_count{plugin_id="object:960"}`:          7,
				`buffer_queue_length{plugin_id="buffer"}`:      3,
				`buffer_total_queued_size{plugin_id="buffer"}`: 165,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.response), func(c *Collector) { c.PermitPlugin = test.permitPlugin })
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_PluginsChange(t *testing.T) {
	polls := []struct {
		response string
		want     map[string]float64 // Nothing when the poll fails.
	}{
		{
			response: `{"plugins": [{"plugin_id": "a", "retry_count": 7}, {"plugin_id": "b", "retry_count": 2}]}`,
			want:     map[string]float64{`retry_count{plugin_id="a"}`: 7, `retry_count{plugin_id="b"}`: 2},
		},
		{
			response: `{"plugins": [{"plugin_id": "b", "retry_count": 3, "buffer_queue_length": 9}]}`,
			want:     map[string]float64{`retry_count{plugin_id="b"}`: 3, `buffer_queue_length{plugin_id="b"}`: 9},
		},
		{response: `not JSON`},
		{response: `{"plugins": []}`, want: map[string]float64{}},
		{
			response: `{"plugins": [{"plugin_id": "a", "retry_count": 0}]}`,
			want:     map[string]float64{`retry_count{plugin_id="a"}`: 0},
		},
	}

	var responses []string
	for _, poll := range polls {
		responses = append(responses, poll.response)
	}
	c := newTestCollector(t, respond(responses...))

	for i, poll := range polls {
		got, err := collecttest.CollectScalarSeries(c)
		if poll.want == nil {
			require.Error(t, err, "poll %d", i)
			continue
		}
		require.NoError(t, err, "poll %d", i)
		assert.Equal(t, poll.want, got, "poll %d", i)
	}
}

func TestCollector_CheckWithoutPluginMetrics(t *testing.T) {
	tests := map[string]struct {
		response     string
		permitPlugin string
	}{
		"no plugins":          {response: `{"plugins": []}`},
		"only inputs":         {response: `{"plugins": [{"plugin_id": "input", "retry_count": null}]}`},
		"no selected plugins": {response: `{"plugins": [{"plugin_id": "a", "retry_count": 1}]}`, permitPlugin: "b"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.response), func(c *Collector) { c.PermitPlugin = test.permitPlugin })

			err := c.Check(t.Context())
			require.ErrorIs(t, err, errNoPluginMetrics)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, errNoPluginMetrics.Error(), public)

			// Fluentd answers correctly, so a running job continues.
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Empty(t, got)
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"not JSON": {
			handler: respond("<html></html>"),
			wantErr: "error on parsing response",
		},
		"wrong type": {
			handler: respond(`{"plugins": [{"plugin_id": "a", "retry_count": 4}, {"plugin_id": "b", "retry_count": "bad"}]}`),
			wantErr: "error on parsing response",
		},
		"no plugin list": {
			handler:    respond(`{}`),
			wantErr:    errNotMonitorAgent.Error(),
			wantPublic: errNotMonitorAgent.Error(),
		},
		"null plugin list": {
			handler:    respond(`{"plugins": null}`),
			wantErr:    errNotMonitorAgent.Error(),
			wantPublic: errNotMonitorAgent.Error(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)

			err := c.Check(t.Context())
			require.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			_, err = collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestCollector_RequestURL(t *testing.T) {
	tests := map[string]struct {
		url  string // Added to the address of the server.
		want string
	}{
		"no path":           {want: "/api/plugins.json"},
		"trailing slash":    {url: "/", want: "/api/plugins.json"},
		"path and query":    {url: "/fluentd?with_config=no", want: "/fluentd/api/plugins.json?with_config=no"},
		"escaped separator": {url: "/logs%2Ffluentd", want: "/logs/fluentd/api/plugins.json"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var got string
			handler := func(w http.ResponseWriter, r *http.Request) {
				got = r.Method + " " + r.RequestURI
				_, _ = w.Write([]byte(`{"plugins": []}`))
			}
			c := newTestCollector(t, handler, func(c *Collector) { c.URL += test.url })
			require.NoError(t, c.Collect(t.Context()))
			assert.Equal(t, "GET "+test.want, got)
		})
	}
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request after cancellation")
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}

// respond serves the responses one by one, and then repeats the last one.
func respond(responses ...string) http.HandlerFunc {
	var requests atomic.Int32
	return func(w http.ResponseWriter, _ *http.Request) {
		i := min(int(requests.Add(1)), len(responses)) - 1
		_, _ = w.Write([]byte(responses[i]))
	}
}

func newTestCollector(t *testing.T, handler http.HandlerFunc, options ...func(*Collector)) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	for _, option := range options {
		option(c)
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
