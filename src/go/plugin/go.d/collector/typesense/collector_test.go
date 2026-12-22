// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"default":     {},
		"missing URL": {prepare: func(c *Collector) { c.URL = "" }, wantErr: "'url' not set"},
		"URL without scheme": {
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8108" },
			wantErr: "cannot be parsed",
		},
		"invalid TLS CA": {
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
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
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

func TestCollector_HealthOnly(t *testing.T) {
	tests := map[string]struct {
		status int
		body   string
		active string
	}{
		"healthy": {body: string(readFile(t, "testdata/v27.0/health_ok.json")), active: "ok"},
		"out of disk": {
			body:   string(readFile(t, "testdata/v27.0/health_nok.json")),
			active: "out_of_disk",
		},
		"resource error takes precedence": {
			body:   `{"ok":true,"resource_error":"OUT_OF_MEMORY"}`,
			active: "out_of_memory",
		},
		"unknown resource error":           {body: `{"ok":true,"resource_error":"UNKNOWN"}`},
		"unhealthy without resource error": {body: `{"ok":false}`},
		"not ready":                        {status: http.StatusServiceUnavailable, body: `{"ok":false}`},
		"not ready and out of disk": {
			status: http.StatusServiceUnavailable,
			body:   `{"ok":false,"resource_error":"OUT_OF_DISK"}`,
			active: "out_of_disk",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, "", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/health", r.URL.Path)
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				_, _ = io.WriteString(w, test.body)
			})
			require.NoError(t, c.Check(t.Context()))
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			reader := c.MetricStore().Read()
			health, ok := reader.StateSet("health_status", nil)
			require.True(t, ok)
			want := map[string]bool{"ok": false, "out_of_disk": false, "out_of_memory": false}
			if test.active != "" {
				want[test.active] = true
			}
			assert.Equal(t, want, health.States)
			_, ok = reader.MeasureSet("stats", nil)
			assert.False(t, ok)
		})
	}
}

// requestCharts requires the request charts, which appear only with statistics.
var requestCharts = collecttest.ChartCoverageExpectation{
	RequiredContexts: map[string][]string{
		"typesense.total_requests":       {"requests"},
		"typesense.latency_by_operation": {"search", "write", "import", "delete"},
	},
}

func TestCollector_NotReadyKeepsStats(t *testing.T) {
	stats := readFile(t, "testdata/v27.0/stats.json")
	c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"ok":false}`)
			return
		}
		_, _ = w.Write(stats)
	})

	require.NoError(t, c.Check(t.Context()))
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, requestCharts)
	health, ok := c.MetricStore().Read().StateSet("health_status", nil)
	require.True(t, ok)
	assert.Equal(t, map[string]bool{"ok": false, "out_of_disk": false, "out_of_memory": false}, health.States)
}

func TestCollector_StatsUnauthorizedWhileNotReady(t *testing.T) {
	stats := readFile(t, "testdata/v27.0/stats.json")
	var ready atomic.Bool
	c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/health" && ready.Load():
			_, _ = io.WriteString(w, `{"ok":true}`)
		case r.URL.Path == "/health":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"ok":false}`)
		case ready.Load():
			_, _ = w.Write(stats)
		default:
			// A starting node rejects a valid key until it has loaded its keys.
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"message":"Forbidden"}`)
		}
	})

	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	_, seen := c.MetricStore().Read().MeasureSet("stats", nil)
	assert.False(t, seen)

	ready.Store(true)
	collecttest.CollectPlan(t, c, engine)
	collecttest.AssertChartCoverage(t, c, requestCharts)
}

func TestCollector_Collect(t *testing.T) {
	health := readFile(t, "testdata/v27.0/health_ok.json")
	stats := readFile(t, "testdata/v27.0/stats.json")
	var calls atomic.Int32
	c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		switch r.URL.Path {
		case "/health":
			assert.Empty(t, r.Header.Get("X-TYPESENSE-API-KEY"))
			_, _ = w.Write(health)
		case "/stats.json":
			assert.Equal(t, "fixture", r.Header.Get("X-TYPESENSE-API-KEY"))
			if calls.Add(1) == 1 {
				_, _ = w.Write(stats)
				return
			}
			// Different values expose transposed operations and replay of the probe.
			_, _ = io.WriteString(w, `{
				"total_requests_per_second": 10.25, "overloaded_requests_per_second": 0.125,
				"search_requests_per_second": 1.25, "search_latency_ms": 11,
				"write_requests_per_second": 2.5, "write_latency_ms": 22,
				"import_requests_per_second": 3.75, "import_latency_ms": 33,
				"delete_requests_per_second": 4.5, "delete_latency_ms": 44
			}`)
		default:
			http.NotFound(w, r)
		}
	})

	require.NoError(t, c.Check(t.Context()))
	assert.EqualValues(t, 1, calls.Load())
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.EqualValues(t, 2, calls.Load())
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		if field, ok := labels.Get("measure_field"); ok {
			got[field] = value
		}
	})
	assert.Equal(t, map[string]float64{
		"total_requests_per_second":      10250,
		"overloaded_requests_per_second": 125,
		"search_requests_per_second":     1250,
		"write_requests_per_second":      2500,
		"import_requests_per_second":     3750,
		"delete_requests_per_second":     4500,
		"search_latency_ms":              11,
		"write_latency_ms":               22,
		"import_latency_ms":              33,
		"delete_latency_ms":              44,
	}, got)
}

func TestCollector_StatsUnauthorized(t *testing.T) {
	stats := readFile(t, "testdata/v27.0/stats.json")
	for name, successes := range map[string]int32{
		"during detection":        0,
		"on the first poll":       1,
		"after a successful poll": 2,
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					_, _ = io.WriteString(w, `{"ok":true}`)
					return
				}
				if calls.Add(1) <= successes {
					_, _ = w.Write(stats)
					return
				}
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"message":"Unauthorized"}`)
			})

			require.NoError(t, c.Check(t.Context()))
			engine := collecttest.NewChartEngine(t, c)
			if successes == 2 {
				collecttest.CollectPlan(t, c, engine)
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
			// Exercise the same planner beyond both chart expiry and metric retention.
			for range 12 {
				plan := collecttest.CollectPlan(t, c, engine)
				reader := c.MetricStore().Read()
				health, ok := reader.StateSet("health_status", nil)
				require.True(t, ok)
				require.True(t, health.States["ok"])
				point, seen := reader.MeasureSet("stats", nil)
				require.Equal(t, successes > 0, seen)
				for _, v := range point.Values {
					require.True(t, math.IsNaN(v))
				}
				assert.Equal(t, len(point.Values), gapCount(plan))
			}
			assert.Equal(t, successes+1, calls.Load(), "stop requesting stats after the first 401")
		})
	}
}

func TestCollector_UnrepresentableStats(t *testing.T) {
	c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		_, _ = io.WriteString(w, `{"total_requests_per_second":1e308,"write_latency_ms":1e20,"search_latency_ms":5}`)
	})

	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.Equal(t, 2, gapCount(plan))
	reader := c.MetricStore().Read(metrix.ReadFlatten())
	v, ok := reader.Value("stats_search_latency_ms", metrix.Labels{
		"measure_field": "search_latency_ms",
	})
	require.True(t, ok)
	assert.Equal(t, 5.0, v)
}

func gapCount(plan chartengine.Plan) int {
	gaps := 0
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				if value.IsEmpty {
					gaps++
				}
			}
		}
	}
	return gaps
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		closed  bool
		stats   bool
		status  int
		body    string
		wantErr string
	}{
		"missing health": {body: `{"other":true}`, wantErr: "no 'ok' field"},
		"invalid health": {body: "bad JSON", wantErr: "request health"},
		"health 404":     {status: http.StatusNotFound, wantErr: "404"},
		"health 401":     {status: http.StatusUnauthorized, wantErr: "401"},
		"health 503 page": {
			status:  http.StatusServiceUnavailable,
			body:    "<html>503 Service Unavailable</html>",
			wantErr: "returned HTTP status code: 503",
		},
		"health 503 without ok": {
			status:  http.StatusServiceUnavailable,
			body:    `{"message":"no upstream"}`,
			wantErr: "returned HTTP status code: 503 (no upstream)",
		},
		"connection refused": {closed: true, wantErr: "request health"},
		"invalid stats":      {stats: true, body: "bad JSON", wantErr: "request stats"},
		"stats forbidden":    {stats: true, status: http.StatusForbidden, wantErr: "403"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.stats && r.URL.Path == "/health" {
					_, _ = io.WriteString(w, `{"ok":true}`)
					return
				}
				if test.status != 0 {
					w.WriteHeader(test.status)
				}
				_, _ = io.WriteString(w, test.body)
			}))
			t.Cleanup(srv.Close)
			if test.closed {
				srv.Close()
			}
			c := New()
			c.URL = srv.URL
			c.APIKey = "fixture"
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(context.Background()) })
			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
		})
	}
}

func TestCollector_AbortAndRecover(t *testing.T) {
	var calls atomic.Int32
	c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		if calls.Add(1) == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"search_requests_per_second":1.5}`)
	})

	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	before, ok := c.MetricStore().Read().MeasureSet("stats", nil)
	require.True(t, ok)
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "503")
	reader := c.MetricStore().Read()
	assert.EqualValues(t, 1, reader.CollectMeta().LastSuccessSeq)
	_, ok = reader.StateSet("health_status", nil)
	assert.False(t, ok, "the failed stats request must also abort health")
	retained, ok := c.MetricStore().Read(metrix.ReadRaw()).MeasureSet("stats", nil)
	require.True(t, ok)
	assert.Equal(t, before, retained)

	collecttest.CollectPlan(t, c, engine)
	assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	assert.EqualValues(t, 3, calls.Load())
}

func TestCollector_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newTestCollector(t, "fixture", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		cancel()
		// Returning now would send an empty response, which the client could read before it sees the cancellation.
		<-r.Context().Done()
	})
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func newTestCollector(t *testing.T, key string, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	c.APIKey = key
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, b)
	return b
}
