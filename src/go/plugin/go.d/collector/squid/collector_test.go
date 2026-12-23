// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:3128" },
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
		report []byte
		want   map[string]float64
	}{
		"Squid report": {
			report: readFile(t, "testdata/counters.txt"),
			want: map[string]float64{
				"client_http.requests":       9019,
				"client_http.hits":           1,
				"client_http.errors":         5,
				"client_http.kbytes_in":      566,
				"client_http.kbytes_out":     16081,
				"client_http.hit_kbytes_out": 11,
				"server.all.requests":        0,
				"server.all.errors":          0,
				"server.all.kbytes_in":       0,
				"server.all.kbytes_out":      0,
			},
		},
		"unusable counters are left out": {
			report: []byte(`
client_http.requests = 7
client_http.hits = 1.5
client_http.errors =
client_http.kbytes_in
server.http.requests = 3
`),
			want: map[string]float64{
				"client_http.requests": 7,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/squid-internal-mgr/counters", r.RequestURI)
				_, _ = w.Write(test.report)
			})
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_ChartCoverage(t *testing.T) {
	c := newTestCollector(t, respond(readFile(t, "testdata/counters.txt")))
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Errors(t *testing.T) {
	const (
		noCounters = "the response has no Squid counters"
		password   = "the cache manager password of Squid is missing or wrong (HTTP 401 Unauthorized)"
		denied     = "the access rules of Squid deny Netdata access to the cache manager (HTTP 403 Forbidden)"
		notFound   = "the server does not provide the Squid counters at the configured URL (HTTP 404 Not Found)"
		proxyLogin = "the proxy login is missing or wrong (HTTP 407 Proxy Authentication Required)"
	)

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"empty response": {
			handler:    respond(nil),
			wantErr:    noCounters,
			wantPublic: noCounters,
		},
		"unrelated response": {
			handler:    respond([]byte("<html><body>Welcome</body></html>")),
			wantErr:    noCounters,
			wantPublic: noCounters,
		},
		"unrelated response with a long line": {
			handler:    respond(bytes.Repeat([]byte("x"), 100_000)),
			wantErr:    noCounters,
			wantPublic: noCounters,
		},
		"incomplete response": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, "client_http.requests = 1\n")
			},
			wantErr: io.ErrUnexpectedEOF.Error(),
		},
		"manager password": {
			handler:    respondStatus(http.StatusUnauthorized),
			wantErr:    password + ": GET '",
			wantPublic: password,
		},
		"access denied": {
			handler:    respondStatus(http.StatusForbidden),
			wantErr:    denied + ": GET '",
			wantPublic: denied,
		},
		"counters disabled": {
			handler:    respondStatus(http.StatusNotFound),
			wantErr:    notFound + ": GET '",
			wantPublic: notFound,
		},
		"proxy authentication": {
			handler:    respondStatus(http.StatusProxyAuthRequired),
			wantErr:    proxyLogin + ": GET '",
			wantPublic: proxyLogin,
		},
		"other status code": {
			handler: respondStatus(http.StatusServiceUnavailable),
			wantErr: "returned HTTP status code: 503",
		},
		"connection refused": {
			wantErr: "error on HTTP request",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			err := c.Check(t.Context())
			assert.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			_, err = collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Empty(t, c.MetricStore().Read(metrix.ReadRaw()).HostScopes())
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

func TestCollector_ProxyCredentials(t *testing.T) {
	const jobCredentials = "Basic am9iOnNlY3JldA==" // job:secret

	tests := map[string]struct {
		viaProxy bool
		password string
		headers  map[string]string
		want     []string
	}{
		"without proxy URL they are sent to Squid": {
			password: "secret",
			want:     []string{jobCredentials},
		},
		"with proxy URL they are sent to the proxy": {
			viaProxy: true,
			password: "secret",
			want:     []string{jobCredentials},
		},
		"a configured header takes precedence": {
			password: "secret",
			headers:  map[string]string{"Proxy-Authorization": "custom"},
			want:     []string{"custom"},
		},
		"without password they are not sent": {},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			report := readFile(t, "testdata/counters.txt")
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// A proxy receives the absolute URL of the endpoint.
				assert.Equal(t, test.viaProxy, r.URL.IsAbs())
				assert.Equal(t, test.want, r.Header.Values("Proxy-Authorization"))
				_, _ = w.Write(report)
			}))
			defer srv.Close()

			c := New()
			c.URL = srv.URL
			if test.viaProxy {
				c.URL = "http://squid.test:3128"
				c.ProxyURL = srv.URL
			}
			c.ProxyUsername = "job"
			c.ProxyPassword = test.password
			c.Headers = test.headers
			require.NoError(t, c.Init(t.Context()))
			defer c.Cleanup(t.Context())

			assert.NoError(t, c.Check(t.Context()))
		})
	}
}

// newTestCollector returns a collector of a server with the given handler, or of a closed port without one.
func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	if handler == nil {
		srv.Close()
	} else {
		t.Cleanup(srv.Close)
	}
	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func respond(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }
}

func respondStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, http.StatusText(code), code) }
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
