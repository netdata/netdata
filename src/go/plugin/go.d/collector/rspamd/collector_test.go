// SPDX-License-Identifier: GPL-3.0-or-later

package rspamd

import (
	"context"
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:11334" },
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

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		response []byte
		want     map[string]float64
	}{
		"Rspamd 3.4 omits some actions": {
			response: readFile(t, "testdata/v3.4-stat.json"),
			want: map[string]float64{
				"ham_total":                     1,
				"spam_total":                    1,
				"actions_reject_total":          1,
				"actions_soft_reject_total":     1,
				"actions_rewrite_subject_total": 1,
				"actions_add_header_total":      1,
				"actions_greylist_total":        1,
				"actions_custom_total":          0,
				"actions_discard_total":         0,
				"actions_quarantine_total":      0,
				"actions_no_action_total":       1,
				"scanned_total":                 1,
				"learned_total":                 1,
				"connections_total":             1,
				"control_connections_total":     117,
			},
		},
		"distinct source totals": {
			response: []byte(`{
				"scanned": 100, "learned": 4, "ham_count": 83, "spam_count": 17,
				"connections": 92, "control_connections": 11,
				"actions": {
					"reject": 1, "soft reject": 2, "rewrite subject": 3, "add header": 5,
					"greylist": 6, "custom": 7, "discard": 8, "quarantine": 9, "no action": 59
				}
			}`),
			want: map[string]float64{
				"ham_total":                     83,
				"spam_total":                    17,
				"actions_reject_total":          1,
				"actions_soft_reject_total":     2,
				"actions_rewrite_subject_total": 3,
				"actions_add_header_total":      5,
				"actions_greylist_total":        6,
				"actions_custom_total":          7,
				"actions_discard_total":         8,
				"actions_quarantine_total":      9,
				"actions_no_action_total":       59,
				"scanned_total":                 100,
				"learned_total":                 4,
				"connections_total":             92,
				"control_connections_total":     11,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.response))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			reader := c.MetricStore().Read()
			for name := range got {
				meta, ok := reader.SeriesMeta(name, nil)
				require.True(t, ok, name)
				assert.Equal(t, metrix.MetricKindCounter, meta.Kind, name)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	const (
		denied    = "Rspamd, or a proxy in front of it, denied access; check the password"
		throttled = "Rspamd rejects all passwords from this address for now, because too many were wrong"
		notRspamd = "the response has no Rspamd statistics"
	)

	tests := map[string]struct {
		handler    http.HandlerFunc
		wantErr    string
		wantPublic string
	}{
		"password rejected": {
			handler:    respondStatus(http.StatusUnauthorized),
			wantErr:    denied + ": GET '",
			wantPublic: denied,
		},
		"password rejected by Rspamd before 3.3": {
			handler:    respondStatus(http.StatusForbidden),
			wantErr:    denied + ": GET '",
			wantPublic: denied,
		},
		"too many wrong passwords": {
			handler:    respondStatus(http.StatusTooManyRequests),
			wantErr:    throttled + ": GET '",
			wantPublic: throttled,
		},
		"not found": {
			handler: http.NotFound,
			wantErr: "returned HTTP status code: 404",
		},
		"unrelated JSON": {
			handler:    respond([]byte(`{"uptime": 12}`)),
			wantErr:    notRspamd,
			wantPublic: notRspamd,
		},
		"missing learned": {
			handler:    respond([]byte(`{"scanned": 0}`)),
			wantErr:    notRspamd,
			wantPublic: notRspamd,
		},
		"null scanned": {
			handler:    respond([]byte(`{"scanned": null, "learned": 0}`)),
			wantErr:    notRspamd,
			wantPublic: notRspamd,
		},
		"invalid counter": {
			handler: respond([]byte(`{"scanned": 1, "learned": 0, "actions": {"reject": "bad"}}`)),
			wantErr: "error on parsing response",
		},
		"invalid JSON": {
			handler: respond([]byte("not JSON")),
			wantErr: "error on parsing response",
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
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_PasswordHeader(t *testing.T) {
	const password = "test-password"
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Password") != password {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"scanned": 0, "learned": 0}`))
	})
	assert.Error(t, c.Check(t.Context()))

	c.Headers = map[string]string{"Password": password}
	assert.NoError(t, c.Check(t.Context()))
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

func TestCollector_Recovery(t *testing.T) {
	responses := make(chan string, 3)
	responses <- `{"scanned": 20, "learned": 3, "actions": {"custom": 4}}`
	responses <- `{"scanned": 99}`
	responses <- `{"scanned": 0, "learned": 0}`
	close(responses)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(<-responses))
	})

	first, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Equal(t, 20.0, first["scanned_total"])
	require.Equal(t, 4.0, first["actions_custom_total"])

	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	reader := c.MetricStore().Read(metrix.ReadRaw())
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	assert.Equal(t, uint64(1), reader.CollectMeta().LastSuccessSeq)
	scanned, ok := reader.Value("scanned_total", nil)
	require.True(t, ok)
	assert.Equal(t, first["scanned_total"], scanned)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := make(map[string]float64, len(first))
	for name := range first {
		want[name] = 0
	}
	assert.Equal(t, want, got)
}

func respond(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }
}

func respondStatus(code int) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}

// newTestCollector returns a collector of a server that answers GET /stat with the handler, or of a closed port without
// one.
func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	mux := http.NewServeMux()
	if handler != nil {
		mux.HandleFunc("GET /stat", handler)
	}
	srv := httptest.NewServer(mux)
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
