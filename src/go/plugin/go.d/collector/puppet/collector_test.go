// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		url     string
		wantErr string
	}{
		"default": {
			url: New().URL,
		},
		"empty URL": {
			wantErr: "config validation: 'url' not set",
		},
		"invalid URL": {
			url:     "127.0.0.1:8140",
			wantErr: "config validation: the URL cannot be parsed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = test.url
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	const distinctValues = `{"status-service":{"status":{"experimental":{"jvm-metrics":{
		"cpu-usage":27.12399,"gc-cpu-usage":1.2349,
		"heap-memory":{"committed":1,"init":2,"max":3,"used":4},
		"non-heap-memory":{"committed":5,"init":6,"max":7,"used":8},
		"file-descriptors":{"used":9,"max":10}}}}}}`
	distinctValuesSeries := map[string]float64{
		"cpu_usage":             27123,
		"gc_cpu_usage":          1234,
		"jvm_heap_committed":    1,
		"jvm_heap_init":         2,
		"jvm_heap_max":          3,
		"jvm_heap_used":         4,
		"jvm_nonheap_committed": 5,
		"jvm_nonheap_init":      6,
		"jvm_nonheap_max":       7,
		"jvm_nonheap_used":      8,
		"fd_used":               9,
		"fd_max":                10,
	}

	for name, test := range map[string]struct {
		response http.HandlerFunc
		want     map[string]float64
	}{
		"Puppet Server 8.4.0": {
			response: respondJSON(http.StatusOK, string(readFile(t, "testdata/status_v1_services.json"))),
			want: map[string]float64{
				"cpu_usage":             49,
				"gc_cpu_usage":          0,
				"fd_max":                524288,
				"fd_used":               234,
				"jvm_heap_committed":    1073741824,
				"jvm_heap_init":         1073741824,
				"jvm_heap_max":          1073741824,
				"jvm_heap_used":         550502400,
				"jvm_nonheap_committed": 334102528,
				"jvm_nonheap_init":      7667712,
				"jvm_nonheap_max":       -1,
				"jvm_nonheap_used":      291591160,
			},
		},
		"distinct values": {
			response: respondJSON(http.StatusOK, distinctValues),
			want:     distinctValuesSeries,
		},
		// Puppet Server sends the whole status with HTTP 503 while it cannot confirm that all its services run.
		"service status unknown": {
			response: respondJSON(http.StatusServiceUnavailable, distinctValues),
			want:     distinctValuesSeries,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/status/v1/services?level=debug", r.RequestURI)
				test.response(w, r)
			})

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

// Puppet Server reports -1 until its first CPU measurement, and always when the measurement is turned off.
func TestCollector_CPUNotMeasured(t *testing.T) {
	c := newTestCollector(t, respondJSON(http.StatusOK, `{"status-service":{"status":{"experimental":{"jvm-metrics":{
		"cpu-usage":-1,"gc-cpu-usage":-1,"file-descriptors":{"used":9,"max":10}}}}}}`))

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.NotContains(t, got, "cpu_usage")
	assert.NotContains(t, got, "gc_cpu_usage")
	assert.Equal(t, 9.0, got["fd_used"])
}

func TestCollector_FailedRequest(t *testing.T) {
	for name, test := range map[string]struct {
		response http.HandlerFunc
		wantErr  string
	}{
		"access denied": {
			response: respond(http.StatusForbidden, "Forbidden request: /status/v1/services (method :get)."),
			wantErr:  "returned HTTP status code: 403",
		},
		"proxy without a server": {
			response: respond(http.StatusServiceUnavailable, "<html>Service Unavailable</html>"),
			wantErr:  "returned HTTP status code: 503",
		},
		"gateway without a server, in JSON": {
			response: respondJSON(http.StatusServiceUnavailable, `{"error":"no upstream"}`),
			wantErr:  "returned HTTP status code: 503",
		},
		// A failed check of the status service itself has a message in place of the status object.
		"failed status check": {
			response: respondJSON(http.StatusServiceUnavailable,
				`{"status-service":{"state":"unknown","status":"Status check timed out after 30 seconds"}}`),
			wantErr: "returned HTTP status code: 503",
		},
		"invalid JSON": {
			response: respond(http.StatusOK, "invalid"),
			wantErr:  "error on parsing response",
		},
		"not Puppet Server": {
			response: respondJSON(http.StatusOK, `{"other-service":{}}`),
			wantErr:  errNoStatusService.Error(),
		},
		"no JVM metrics": {
			response: respondJSON(http.StatusOK, `{"status-service":{"status":{"experimental":{}}}}`),
			wantErr:  errNoJVMMetrics.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.response)
			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)

			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, respond(http.StatusOK, "{}"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func respond(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

func respondJSON(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		respond(code, body)(w, r)
	}
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
