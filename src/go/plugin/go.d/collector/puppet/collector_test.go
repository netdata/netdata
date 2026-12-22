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

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestArtifacts(t *testing.T) {
	// The DynCfg form sets a retry interval even when file jobs default to no retry.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["puppet"], New().Config, "autodetection_retry")

	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), c.ChartTemplateYAML(), nil)
}

func TestCollector_Init(t *testing.T) {
	for name, test := range map[string]struct {
		url     string
		wantErr bool
	}{
		"defaults":    {url: New().URL},
		"missing URL": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.URL = test.url
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	status := readFile(t, "testdata/serviceStatusResponse.json")
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/status/v1/services?level=debug", r.RequestURI)
		_, _ = w.Write(status)
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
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
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_StatusErrors(t *testing.T) {
	reply := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
	}

	for name, test := range map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"connection refused": {wantErr: "error on HTTP request"},
		"HTTP error": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"invalid JSON": {
			handler: reply("invalid"),
			wantErr: "error on parsing response",
		},
		"unrelated response": {
			handler: reply(`{"other-service": {}}`),
			wantErr: "not puppet service status data",
		},
		"missing JVM metrics": {
			handler: reply(`{"status-service":{"status":{"experimental":{}}}}`),
			wantErr: "no metrics collected",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)

			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_CollectRecoversAfterCancellation(t *testing.T) {
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status-service":{"status":{"experimental":{"jvm-metrics":{"gc-cpu-usage":1.2349}}}}}`)
	})
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, float64(1234), got["gc_cpu_usage"])
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if handler == nil {
		srv.Close() // Exercise a refused connection without relying on a fixed port.
	}

	c := New()
	c.URL = srv.URL
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	return c
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
