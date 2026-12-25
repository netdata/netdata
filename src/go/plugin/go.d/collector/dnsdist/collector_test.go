// SPDX-License-Identifier: GPL-3.0-or-later

package dnsdist

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: true,
		},
		"URL without scheme": {
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8083" },
			wantErr: true,
		},
		"invalid TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

// An Init error is not retried, so a token file that appears after Netdata starts must fail Check instead.
func TestCollector_MissingBearerTokenFile(t *testing.T) {
	c := New()
	c.BearerTokenFile = filepath.Join(t.TempDir(), "token")

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	assert.ErrorContains(t, c.Check(t.Context()), "bearer token file")
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/v1.5.1/jsonstat.json")
	require.NoError(t, err)
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/jsonstat?command=stats", r.URL.RequestURI())
		_, _ = w.Write(data)
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Empty(t, c.MetricStore().Read().HostScopes())

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"queries_total":                1003,
		"rdqueries_total":              1003,
		"empty_queries_total":          1,
		"rule_drop_total":              1,
		"dyn_blocked_total":            1,
		"no_policy_total":              1,
		"noncompliant_queries_total":   1,
		"acl_drops_total":              1,
		"self_answered_total":          1,
		"rule_nxdomain_total":          1,
		"rule_refused_total":           1,
		"trunc_failures_total":         1,
		"responses_total":              1003,
		"downstream_send_errors_total": 1,
		"downstream_timeouts_total":    1,
		"servfail_responses_total":     1,
		"noncompliant_responses_total": 1,
		"cache_hits_total":             1,
		"cache_misses_total":           1,
		"cpu_sys_msec_total":           411,
		"cpu_user_msec_total":          939,
		"real_memory_usage_bytes":      202125312,
		"latency_0_1ms_total":          1,
		"latency_1_10ms_total":         3,
		"latency_10_50ms_total":        996,
		"latency_50_100ms_total":       1,
		"latency_100_1000ms_total":     4,
		"latency_slow_total":           1,
		"latency_avg100_us":            14237.416845242331,
		"latency_avg1000_us":           9728.0972656536997,
		"latency_avg10000_us":          1514.0804874856037,
		"latency_avg1000000_us":        15.0804874856037,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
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
		"credentials rejected": {
			handler: func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "<h1>Unauthorized</h1>", http.StatusUnauthorized)
			},
			wantErr:    "DNSdist did not accept the API key or password (HTTP 401 Unauthorized): GET '",
			wantPublic: "DNSdist did not accept the API key or password (HTTP 401 Unauthorized)",
		},
		"invalid JSON": {
			handler: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("not JSON")) },
			wantErr: "parsing response",
		},
		"connection refused": {
			wantErr: "HTTP request",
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
			assert.Empty(t, c.MetricStore().Read().HostScopes())
		})
	}
}

func TestCollector_CollectRecovery(t *testing.T) {
	responses := make(chan string, 3)
	responses <- `{"queries":17,"responses":13}`
	responses <- `{"queries":91,"responses":"invalid"}`
	responses <- `{"queries":23}`
	close(responses)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(<-responses))
	})

	first, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Equal(t, 17.0, first["queries_total"])
	require.Equal(t, 13.0, first["responses_total"])

	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	reader := c.MetricStore().Read(metrix.ReadRaw())
	value, ok := reader.Value("queries_total", nil)
	require.True(t, ok)
	assert.Equal(t, first["queries_total"], value)
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	// A successful partial response resets omitted fields to their JSON zero values.
	first["queries_total"] = 23
	first["responses_total"] = 0
	assert.Equal(t, first, got)
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request after cancellation")
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)

	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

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
