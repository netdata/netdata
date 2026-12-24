// SPDX-License-Identifier: GPL-3.0-or-later

package nginxunit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := []byte(readFile(t, "testdata/config.json"))
	configYAML := []byte(readFile(t, "testdata/config.yaml"))
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8000" },
			wantErr: "config validation: the URL cannot be parsed",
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
	tests := map[string]struct {
		status string
		want   map[string]float64
	}{
		"v1.29.1": {
			status: readFile(t, "testdata/v1.29.1/status.json"),
			want: map[string]float64{
				"connections_accepted_total": 1,
				"connections_active":         1,
				"connections_closed_total":   1,
				"connections_idle":           1,
				"requests_total":             1,
			},
		},
		"v1.34.2": {
			status: readFile(t, "testdata/v1.34.2/status.json"),
			want: map[string]float64{
				"connections_accepted_total": 24,
				"connections_active":         2,
				"connections_closed_total":   19,
				"connections_idle":           3,
				"requests_total":             23,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/control/status", r.URL.Path)
				_, _ = w.Write([]byte(test.status))
			})
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	const notUnit = "the response is not an NGINX Unit status"

	tests := map[string]struct {
		code       int
		body       string
		wantErr    string
		wantPublic string
	}{
		"HTTP error": {
			code:    http.StatusBadGateway,
			body:    "<html></html>",
			wantErr: "502",
		},
		"HTTP error with the Unit reason": {
			code:    http.StatusNotFound,
			body:    `{"error": "Invalid path."}`,
			wantErr: "404 (Invalid path.)",
		},
		"not JSON": {
			code:    http.StatusOK,
			body:    "<html></html>",
			wantErr: "error on parsing response",
		},
		"no connections": {
			code:       http.StatusOK,
			body:       `{"requests": {"total": 1}}`,
			wantErr:    notUnit,
			wantPublic: notUnit,
		},
		"no requests": {
			code:       http.StatusOK,
			body:       `{"connections": {"accepted": 1, "active": 0, "idle": 0, "closed": 1}}`,
			wantErr:    notUnit,
			wantPublic: notUnit,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.code)
				_, _ = w.Write([]byte(test.body))
			})

			err := c.Check(t.Context())
			require.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			_, err = collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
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

func readFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return string(data)
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL + "/control"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
