// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, &Collector{}, configJSON, configYAML)
}

func TestCollector_Artifacts(t *testing.T) {
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), c.ChartTemplateYAML(), nil)

	// The existing DynCfg form enables detection retries by default for jobs created in the UI.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["phpfpm"], c.Config, "autodetection_retry")
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr bool
	}{
		"default config": {},
		"no endpoint": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: true,
		},
		"missing socket takes precedence over URL": {
			prepare: func(c *Collector) { c.Socket = "testdata/missing.sock" },
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Cleanup(t.Context())
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.NotNil(t, c.client)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		path        string
		query       string
		requests    float64
		maxDuration float64
		avgDuration float64
	}{
		"JSON":                           {path: "status.json", query: "?json", requests: 21},
		"text":                           {path: "status.txt", requests: 19},
		"full JSON without idle workers": {path: "status-full-no-idle.json", query: "?full&json", requests: 22},
		"full JSON": {
			path:        "status-full.json",
			query:       "?full&json",
			requests:    22,
			maxDuration: 919,
			avgDuration: 459,
		},
		"full text": {
			path:        "status-full.txt",
			query:       "?full",
			requests:    20,
			maxDuration: 536,
			avgDuration: 268,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			data := readFile(t, "testdata/"+test.path)
			c := newTestCollector(t, test.query, func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write(data)
			})

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			want := map[string]float64{
				"active_processes":           1,
				"max_active_processes":       1,
				"idle_processes":             1,
				"requests_total":             test.requests,
				"max_children_reached_total": 0,
				"slow_requests_total":        0,
			}
			if test.maxDuration != 0 {
				// Both full fixtures include an overflowing request duration decoded as zero.
				want["request_duration_microseconds_min"] = 0
				want["request_duration_microseconds_max"] = test.maxDuration
				want["request_duration_microseconds_avg"] = test.avgDuration
				want["request_cpu_percent_min"] = 0
				want["request_cpu_percent_max"] = 10
				want["request_cpu_percent_avg"] = 5
				want["request_memory_bytes_min"] = 2093045
				want["request_memory_bytes_max"] = 2097152
				want["request_memory_bytes_avg"] = 2095098
			}
			assert.Equal(t, want, readings(c))
		})
	}
}

func TestCollector_IdleWorkerGaps(t *testing.T) {
	// The pool reports idle capacity even when no process row is Idle.
	noIdle := readFile(t, "testdata/status-full-no-idle.json")
	full := []byte(`{
		"active processes":4,"max active processes":12,"idle processes":2,
		"accepted conn":412,"max children reached":6,"slow requests":7,
		"processes":[
			{"state":"Idle","request duration":7881,"last request cpu":2.9,"last request memory":2000},
			{"state":"Idle","request duration":8880,"last request cpu":5.9,"last request memory":3001}
		]
	}`)
	var busy atomic.Bool
	c := newTestCollector(t, "?full&json", func(w http.ResponseWriter, _ *http.Request) {
		if busy.Load() {
			_, _ = w.Write(noIdle)
		} else {
			_, _ = w.Write(full)
		}
	})
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	collectGaps := func(first bool) []string {
		t.Helper()
		var gaps []string
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			update, ok := action.(chartengine.UpdateChartAction)
			if !ok {
				require.True(t, first, "unexpected chart change %T", action)
				continue
			}
			for _, v := range update.Values {
				if v.IsEmpty {
					gaps = append(gaps, update.ChartID+"/"+v.Name)
				}
			}
		}
		return gaps
	}

	// A full probe must not fill gaps on the first scheduled poll.
	busy.Store(true)
	gaps := collectGaps(true)
	require.NotEmpty(t, gaps)

	busy.Store(false)
	assert.Empty(t, collectGaps(false))
	assert.Equal(t, map[string]float64{
		"active_processes":                  4,
		"max_active_processes":              12,
		"idle_processes":                    2,
		"requests_total":                    412,
		"max_children_reached_total":        6,
		"slow_requests_total":               7,
		"request_duration_microseconds_min": 7881,
		"request_duration_microseconds_max": 8880,
		"request_duration_microseconds_avg": 8380,
		"request_cpu_percent_min":           2,
		"request_cpu_percent_max":           5,
		"request_cpu_percent_avg":           3,
		"request_memory_bytes_min":          2000,
		"request_memory_bytes_max":          3001,
		"request_memory_bytes_avg":          2500,
	}, readings(c))

	// Stay busy past both chart and store expiry, then recover in place.
	busy.Store(true)
	for range 12 {
		assert.ElementsMatch(t, gaps, collectGaps(false))
	}
	busy.Store(false)
	assert.Empty(t, collectGaps(false))
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		query string
		body  string
		code  int
	}{
		"invalid text":   {body: "invalid status"},
		"invalid JSON":   {query: "?json", body: "{"},
		"empty response": {},
		"HTTP error":     {code: http.StatusNotFound},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.query, func(w http.ResponseWriter, _ *http.Request) {
				if test.code != 0 {
					w.WriteHeader(test.code)
				}
				_, _ = w.Write([]byte(test.body))
			})
			require.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, "", http.NotFound)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func newTestCollector(t *testing.T, query string, handler http.HandlerFunc) *Collector {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	c := New()
	c.URL = server.URL + "/status" + query
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func readings(c *Collector) map[string]float64 {
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if !math.IsNaN(value) {
			got[name] = value
		}
	})
	return got
}
