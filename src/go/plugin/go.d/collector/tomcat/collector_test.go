// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//go:embed testdata/config.json
var dataConfigJSON []byte

//go:embed testdata/config.yaml
var dataConfigYAML []byte

//go:embed testdata/server_status.xml
var dataServerStatus string

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestArtifacts(t *testing.T) {
	c := New()
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)

	// The DynCfg form sets a retry interval, while file jobs use the framework default.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["tomcat"], c.Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		configure func(*Collector)
		wantErr   bool
	}{
		"default config": {},
		"no URL": {
			configure: func(c *Collector) { c.URL = "" },
			wantErr:   true,
		},
		"missing TLS CA": {
			configure: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr:   true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.configure != nil {
				test.configure(c)
			}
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
	c, _ := newTestCollector(t, dataServerStatus)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := map[string]float64{
		"jvm_memory_free": 144529816,
		"jvm_memory_used": 34776680,
	}
	for _, name := range []string{"http-nio-8080", "http-nio-8081"} {
		labels := fmt.Sprintf(`{connector_name=%q}`, name)
		want["connector_requests"+labels] = 4838
		want["connector_errors"+labels] = 24
		want["connector_processing_time"+labels] = 28326
		want["connector_bytes_received"+labels] = 0
		want["connector_bytes_sent"+labels] = 12174519
		want["connector_threads_busy"+labels] = 1
		want["connector_threads_idle"+labels] = 9
	}
	for name, pool := range map[string]struct {
		kind                 string
		committed, used, max float64
	}{
		"G1 Eden Space":                  {"Heap memory", 108003328, 23068672, -1},
		"G1 Old Gen":                     {"Heap memory", 66060288, 6175120, 1914699776},
		"G1 Survivor Space":              {"Heap memory", 5242880, 5040192, -1},
		"CodeHeap non-nmethods":          {"Non-heap memory", 2555904, 1477888, 5840896},
		"CodeHeap non-profiled nmethods": {"Non-heap memory", 4587520, 4536704, 122908672},
		"CodeHeap profiled nmethods":     {"Non-heap memory", 13172736, 13132032, 122908672},
		"Compressed Class Space":         {"Non-heap memory", 1900544, 1712872, 1073741824},
		"Metaspace":                      {"Non-heap memory", 18939904, 18537336, -1},
	} {
		labels := fmt.Sprintf(`{mempool_name=%q,mempool_type=%q}`, name, pool.kind)
		want["jvm_memory_pool_committed"+labels] = pool.committed
		want["jvm_memory_pool_used"+labels] = pool.used
		want["jvm_memory_pool_max"+labels] = pool.max
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_StatusErrors(t *testing.T) {
	tests := map[string]struct {
		body    string
		wantErr string
	}{
		"unexpected root": {body: "<root/>", wantErr: "parsing response"},
		"malformed XML":   {body: "<status>", wantErr: "parsing response"},
		"no connectors":   {body: "<status><jvm/></status>", wantErr: "no connectors"},
		"invalid counter": {
			body:    `<status><connector name="a"><requestInfo requestCount="bad"/></connector></status>`,
			wantErr: "parsing response",
		},
		"Unix socket connectors with the same chart ID": {
			body: `<status>
				<connector name='"http-nio-/tmp/one.two.sock"'><requestInfo requestCount="1"/></connector>
				<connector name='"http-nio-/tmp/one_two.sock"'><requestInfo requestCount="3"/></connector>
			</status>`,
			wantErr: "connectors share a chart ID",
		},
		"memory pools with the same chart ID": {
			body: `<status>
				<jvm><memorypool name="Pool A"/><memorypool name="Pool_A"/></jvm>
				<connector name='"http-nio-8080"'/>
			</status>`,
			wantErr: "memory pools share a chart ID",
		},
		"connection refused": {wantErr: "HTTP request"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, test.body)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledRequest(t *testing.T) {
	c, _ := newTestCollector(t, dataServerStatus)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)

	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// An empty initial response simulates a closed endpoint.
func newTestCollector(t *testing.T, status string) (*Collector, func(string)) {
	t.Helper()
	var response atomic.Value
	response.Store(status)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/base/manager/status?XML=true", r.URL.RequestURI())
		_, _ = io.WriteString(w, response.Load().(string))
	}))
	t.Cleanup(srv.Close)
	if status == "" {
		srv.Close()
	}

	c := New()
	c.URL = srv.URL + "/base?other=true"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, func(status string) { response.Store(status) }
}
