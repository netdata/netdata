// SPDX-License-Identifier: GPL-3.0-or-later

package nginx

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataNginxStatus, _   = os.ReadFile("testdata/status.txt")
	dataTengineStatus, _ = os.ReadFile("testdata/tengine-status.txt")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":    dataConfigJSON,
		"dataConfigYAML":    dataConfigYAML,
		"dataNginxStatus":   dataNginxStatus,
		"dataTengineStatus": dataTengineStatus,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {prepare: func(*Collector) {}},
		"no URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: true,
		},
		"missing TLS CA file": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.prepare(c)

			err := c.Init(t.Context())

			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })

	require.NoError(t, c.Init(t.Context()))
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		page []byte
		want map[string]float64
	}{
		"NGINX": {
			page: dataNginxStatus,
			want: map[string]float64{
				"connections_active":         10,
				"connections_reading":        2,
				"connections_writing":        1,
				"connections_waiting":        7,
				"connections_accepted_total": 18,
				"connections_handled_total":  18,
				"requests_total":             78,
			},
		},
		"NGINX that dropped connections": {
			page: bytes.Replace(dataNginxStatus, []byte("18 18"), []byte("18 15"), 1),
			want: map[string]float64{
				"connections_active":         10,
				"connections_reading":        2,
				"connections_writing":        1,
				"connections_waiting":        7,
				"connections_accepted_total": 18,
				"connections_handled_total":  15,
				"requests_total":             78,
			},
		},
		"Tengine": {
			page: dataTengineStatus,
			want: map[string]float64{
				"connections_active":         1,
				"connections_reading":        0,
				"connections_writing":        1,
				"connections_waiting":        0,
				"connections_accepted_total": 1140,
				"connections_handled_total":  1140,
				"requests_total":             1140,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.page))
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectErrors(t *testing.T) {
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"not a status page": {
			handler: respond([]byte("<html>Welcome to nginx!</html>")),
			wantErr: "no NGINX status in the response",
		},
		"incomplete status page": {
			handler: respond(bytes.TrimSuffix(dataNginxStatus, []byte("Waiting: 7 \n"))),
			wantErr: "no NGINX status in the response",
		},
		"total out of range": {
			handler: respond(bytes.Replace(dataNginxStatus, []byte("78"), []byte("9223372036854775808"), 1)),
			wantErr: "value out of range",
		},
		"truncated response": {
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "1000")
				respond(dataNginxStatus)(w, r)
			},
			wantErr: "read stub status",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
		})
	}
}

func TestCollector_LifecycleContextCancelsHTTPRequest(t *testing.T) {
	tests := map[string]func(*Collector, context.Context) error{
		"check":   (*Collector).Check,
		"collect": (*Collector).Collect,
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			requestReceived := make(chan struct{})
			requestCanceled := make(chan struct{})
			releaseServer := make(chan struct{})
			c := newTestCollector(t, func(_ http.ResponseWriter, r *http.Request) {
				close(requestReceived)
				select {
				case <-r.Context().Done():
					close(requestCanceled)
				case <-releaseServer:
				}
			}, func(c *Collector) { c.Timeout = confopt.Duration(time.Minute) })
			defer close(releaseServer)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- run(c, ctx) }()

			waitFor(t, requestReceived, "the request was not received")
			cancel()
			waitFor(t, requestCanceled, "the request was not canceled")
			require.ErrorIs(t, waitFor(t, done, "the collector did not return"), context.Canceled)
		})
	}
}

func TestCollector_HidesURLPassword(t *testing.T) {
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	tests := map[string]struct {
		url     string
		wantLog string
		wantErr string
	}{
		"endpoint is down": {
			url:     "http://jdoe:x9k4@127.0.0.1:1/stub_status",
			wantLog: "using URL http://jdoe:xxxxx@127.0.0.1:1/stub_status",
			wantErr: "error on HTTP request to 'http://jdoe:xxxxx@127.0.0.1:1/stub_status'",
		},
		"URL cannot be parsed": {
			url:     "http://jdoe:x9%k4@127.0.0.1/stub_status",
			wantLog: "using URL <invalid URL>",
			wantErr: "failed to create HTTP request: the URL cannot be parsed",
		},
		"URL has no scheme": {
			url:     "jdoe:x9k4@127.0.0.1/stub_status",
			wantLog: "using URL <invalid URL>",
			wantErr: "failed to create HTTP request: the URL must start with 'http://' or 'https://'",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			collr := New()
			collr.Logger = logger.NewWithWriter(&logs)
			collr.URL = test.url

			require.NoError(t, collr.Init(t.Context()))
			err := collr.Check(t.Context())

			require.ErrorContains(t, err, test.wantErr)
			assert.Contains(t, logs.String(), test.wantLog)
			for _, part := range []string{"x9", "k4"} {
				assert.NotContains(t, err.Error(), part)
				assert.NotContains(t, logs.String(), part)
			}
		})
	}
}

func respond(page []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(page) }
}

// newTestCollector returns an initialized collector of a server with the given handler.
func newTestCollector(t *testing.T, handler http.HandlerFunc, options ...func(*Collector)) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL + "/stub_status"
	for _, set := range options {
		set(c)
	}
	require.NoError(t, c.Init(t.Context()))
	return c
}

func waitFor[T any](t *testing.T, ch <-chan T, failure string) T {
	t.Helper()
	var value T
	select {
	case value = <-ch:
	case <-time.After(5 * time.Second):
		require.FailNow(t, failure)
	}
	return value
}
