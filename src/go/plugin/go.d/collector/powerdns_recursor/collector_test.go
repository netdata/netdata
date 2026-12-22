// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Artifacts(t *testing.T) {
	c := New()
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
	// DynCfg enables retries by default. File jobs must opt in.
	creator := collectorapi.DefaultRegistry["powerdns_recursor"]
	collecttest.AssertConfigSchemaDefaults(t, creator, c.Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			config: New().Config,
		},
		"fails on unset URL": {
			wantFail: true,
			config: Config{
				HTTPConfig: web.HTTPConfig{
					RequestConfig: web.RequestConfig{URL: ""},
				},
			},
		},
		"fails on invalid TLSCA": {
			wantFail: true,
			config: Config{
				HTTPConfig: web.HTTPConfig{
					RequestConfig: web.RequestConfig{
						URL: "http://127.0.0.1:38001",
					},
					ClientConfig: web.ClientConfig{
						TLSConfig: tlscfg.TLSConfig{TLSCA: "testdata/tls"},
					},
				},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config
			defer collr.Cleanup(t.Context())

			if test.wantFail {
				assert.Error(t, collr.Init(t.Context()))
			} else {
				assert.NoError(t, collr.Init(t.Context()))
			}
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
	data, err := os.ReadFile("testdata/v4.3.1/statistics.json")
	require.NoError(t, err)
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/servers/localhost/statistics", r.URL.RequestURI())
		_, _ = w.Write(data)
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Empty(t, c.MetricStore().Read().HostScopes())
	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)

	// The remaining charted statistics in the 4.3.1 fixture are all one.
	for name, value := range map[string]float64{
		`statistics_all-outqueries{measure_field="all-outqueries"}`: 41,
		`statistics_cache-entries{measure_field="cache-entries"}`:   171,
	} {
		require.Contains(t, got, name)
		assert.Equal(t, value, got[name])
		delete(got, name)
	}
	require.NotEmpty(t, got)
	for name, value := range got {
		assert.Equal(t, 1.0, value, name)
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	authoritative, err := os.ReadFile("testdata/authoritative/statistics.json")
	require.NoError(t, err)
	tests := map[string]struct {
		body    string
		status  int
		closed  bool
		wantErr string
	}{
		"authoritative server": {
			body:    string(authoritative),
			wantErr: "PowerDNS Recursor metrics",
		},
		"no statistics": {
			body:    "[]",
			wantErr: "PowerDNS Recursor metrics",
		},
		"missing tcp questions": {
			body:    `[{"name":"over-capacity-drops","type":"StatisticItem","value":"1"}]`,
			wantErr: "PowerDNS Recursor metrics",
		},
		"missing over capacity drops": {
			body:    `[{"name":"tcp-questions","type":"StatisticItem","value":"1"}]`,
			wantErr: "PowerDNS Recursor metrics",
		},
		"invalid marker values": {
			body: `[{"name":"tcp-questions","type":"StatisticItem","value":"7"},
				{"name":"over-capacity-drops","type":"StatisticItem","value":2},
				{"name":"over-capacity-drops","type":"StatisticItem","value":"9223372036854775808"},
				{"name":"over-capacity-drops","type":"MapStatisticItem","value":"5"}]`,
			wantErr: "PowerDNS Recursor metrics",
		},
		"invalid JSON":       {body: "invalid", wantErr: "parsing response"},
		"not found":          {status: http.StatusNotFound, wantErr: "404"},
		"connection refused": {closed: true, wantErr: "HTTP request"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var handler http.HandlerFunc
			if !test.closed {
				handler = func(w http.ResponseWriter, _ *http.Request) {
					if test.status != 0 {
						w.WriteHeader(test.status)
					}
					_, _ = w.Write([]byte(test.body))
				}
			}
			c := newTestCollector(t, handler)
			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
			assert.Empty(t, c.MetricStore().Read(metrix.ReadRaw()).HostScopes())
		})
	}
}

func TestCollector_PartialStatistics(t *testing.T) {
	full, err := os.ReadFile("testdata/v4.3.1/statistics.json")
	require.NoError(t, err)
	partial := []byte(`[
		{"name":"tcp-questions","type":"StatisticItem","value":"2"},
		{"name":"over-capacity-drops","type":"StatisticItem","value":"0"},
		{"name":"tcp-questions","type":"StatisticItem","value":"7"},
		{"name":"tcp-questions","type":"StatisticItem","value":"bad"},
		{"name":"cache-hits","type":"StatisticItem","value":5},
		{"name":"cache-misses","type":"MapStatisticItem","value":"4"},
		{"name":"uptime","type":"StatisticItem","value":"83"}
	]`)
	responses := make(chan []byte, 1)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		select {
		case data := <-responses:
			_, _ = w.Write(data)
		default:
			t.Error("unexpected request")
		}
	})
	engine := collecttest.NewChartEngine(t, c)
	first := true
	poll := func(body []byte) (gaps []string, values []int64) {
		t.Helper()
		responses <- body
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction, chartengine.CreateDimensionAction:
				require.True(t, first, "unexpected late definition: %v", a)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						gaps = append(gaps, a.ChartID+"/"+v.Name)
					} else {
						values = append(values, v.Int64)
					}
				}
			default:
				t.Fatalf("unexpected chart change %T", a)
			}
		}
		first = false
		return gaps, values
	}

	// Missing readings on the first poll must already have dimensions.
	missing, values := poll(partial)
	require.NotEmpty(t, missing)
	assert.ElementsMatch(t, []int64{0, 7}, values)
	gaps, measured := poll(full)
	assert.Empty(t, gaps)
	assert.Len(t, measured, len(missing)+len(values))

	// An invalid response must not commit the changed counter.
	responses <- []byte(`[{"name":"tcp-questions","type":"StatisticItem","value":"99"}]`)
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	value, ok := reader.Value("statistics_tcp-questions", metrix.Labels{metrix.MeasureSetFieldLabel: "tcp-questions"})
	require.True(t, ok)
	assert.Equal(t, 1.0, value)

	// Recover, keep gaps past chart and store expiry, and recover all fields in place.
	for range 12 {
		gaps, values = poll(partial)
		assert.ElementsMatch(t, missing, gaps)
		assert.ElementsMatch(t, []int64{0, 7}, values)
	}
	gaps, values = poll(full)
	assert.Empty(t, gaps)
	assert.ElementsMatch(t, measured, values)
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
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	return c
}
