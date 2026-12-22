// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["powerdns"], c.Config, "autodetection_retry")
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8081" },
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

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/v4.3.0/statistics.json")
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
	// All charted StatisticItems in this fixture have the value "1".
	require.NotEmpty(t, got)
	for name, value := range got {
		assert.Equal(t, 1.0, value, name)
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	recursor, err := os.ReadFile("testdata/recursor/statistics.json")
	require.NoError(t, err)

	tests := map[string]struct {
		body    string
		status  int
		closed  bool
		wantErr string
	}{
		"recursor": {
			body:    string(recursor),
			wantErr: "PowerDNS Authoritative Server",
		},
		"recursor marker after shared statistic": {
			body: `[{"name":"latency","type":"StatisticItem","value":"35"},
				{"name":"tcp-questions","type":"StatisticItem","value":"0"}]`,
			wantErr: "PowerDNS Authoritative Server",
		},
		"other recursor marker": {
			body:    `[{"name":"over-capacity-drops","type":"StatisticItem","value":"0"}]`,
			wantErr: "PowerDNS Authoritative Server",
		},
		"empty response": {
			body:    "[]",
			wantErr: "no metrics",
		},
		"no integer statistics": {
			body: `[{"name":"latency","type":"StatisticItem","value":"1.5"},
				{"name":"udp-queries","type":"StatisticItem","value":12},
				{"name":"tcp-queries","type":"StatisticItem","value":"9223372036854775808"},
				{"name":"query-cache-hit","type":"MapStatisticItem","value":"10"}]`,
			wantErr: "no metrics",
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

func TestCollector_CollectRecovery(t *testing.T) {
	const uncharted = `[{"name":"uptime","type":"StatisticItem","value":"83"}]`
	responses := make(chan string, 4)
	responses <- uncharted
	responses <- `[{"name":"latency","type":"StatisticItem","value":"17"}]`
	responses <- uncharted
	responses <- `[{"name":"latency","type":"StatisticItem","value":"23"}]`
	close(responses)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(<-responses))
	})

	// Detection recognizes valid statistics even if none of them can update a chart.
	require.NoError(t, c.Check(t.Context()))
	key := `statistics_latency{measure_field="latency"}`
	first, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	require.Equal(t, 17.0, first[key])

	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "no metrics")
	reader := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	value, ok := reader.Value("statistics_latency", metrix.Labels{
		metrix.MeasureSetFieldLabel: "latency",
	})
	require.True(t, ok)
	assert.Equal(t, first[key], value)

	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, 23.0, got[key])
}

func TestCollector_PartialStatistics(t *testing.T) {
	full, err := os.ReadFile("testdata/v4.3.0/statistics.json")
	require.NoError(t, err)
	partial := []byte(`[
		{"name":"udp-queries","type":"StatisticItem","value":"77"},
		{"name":"udp-queries","type":"StatisticItem","value":"0"},
		{"name":"udp-queries","type":"StatisticItem","value":"bad"},
		{"name":"latency","type":"StatisticItem","value":5},
		{"name":"tcp-questions","type":"StatisticItem","value":"bad"},
		{"name":"over-capacity-drops","type":"RingStatisticItem","value":"4"},
		{"name":"uptime","type":"StatisticItem","value":"83"}
	]`)
	responses := make(chan []byte, 1)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		select {
		case body := <-responses:
			_, _ = w.Write(body)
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
				require.True(t, first, "late definition: %v", a)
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

	// A partial first poll must already define every dimension, with only the real zero measured.
	firstGaps, values := poll(partial)
	require.NotEmpty(t, firstGaps)
	assert.Equal(t, []int64{0}, values)
	gaps, measured := poll(full)
	assert.Empty(t, gaps)
	assert.Len(t, measured, len(firstGaps)+len(values))

	// Keep the partial response past both chart and store expiry, then recover in place.
	for range 12 {
		gaps, values = poll(partial)
		assert.ElementsMatch(t, firstGaps, gaps)
		assert.Equal(t, []int64{0}, values)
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
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
