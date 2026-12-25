// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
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
			prepare: func(c *Collector) { c.URL = "127.0.0.1:9600" },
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
		stats []byte
		want  map[string]float64
	}{
		"v7.3.0": {
			stats: readFile(t, "testdata/v7.3.0/node_stats.json"),
			want: map[string]float64{
				"jvm_threads":                             28,
				"jvm_heap_used_percent":                   35,
				"jvm_heap_committed_bytes":                528154624,
				"jvm_heap_used_bytes":                     189973480,
				"jvm_pool_eden_committed_bytes":           69795840,
				"jvm_pool_eden_used_bytes":                2600120,
				"jvm_pool_survivor_committed_bytes":       8716288,
				"jvm_pool_survivor_used_bytes":            1428536,
				"jvm_pool_old_committed_bytes":            449642496,
				"jvm_pool_old_used_bytes":                 185944824,
				"jvm_gc_eden_collections_total":           5796,
				"jvm_gc_eden_duration_milliseconds_total": 45008,
				"jvm_gc_old_collections_total":            7,
				"jvm_gc_old_duration_milliseconds_total":  3263,
				"jvm_uptime_milliseconds":                 699809475,
				"open_file_descriptors":                   101,

				"events_in_total":                               567639,
				"events_filtered_total":                         567639,
				"events_out_total":                              567639,
				"events_duration_milliseconds_total":            5027018,
				"events_queue_push_duration_milliseconds_total": 84241,

				`pipeline_events_in_total{pipeline="pipeline-1"}`:                               567639,
				`pipeline_events_filtered_total{pipeline="pipeline-1"}`:                         567639,
				`pipeline_events_out_total{pipeline="pipeline-1"}`:                              567639,
				`pipeline_events_duration_milliseconds_total{pipeline="pipeline-1"}`:            5027018,
				`pipeline_events_queue_push_duration_milliseconds_total{pipeline="pipeline-1"}`: 84241,
			},
		},
		"v9.6.0 with several pipelines, one of them broken": {
			stats: readFile(t, "testdata/v9.6.0/node_stats.json"),
			want: map[string]float64{
				"jvm_threads":                             39,
				"jvm_heap_used_percent":                   44,
				"jvm_heap_committed_bytes":                536870912,
				"jvm_heap_used_bytes":                     239602728,
				"jvm_pool_eden_committed_bytes":           320864256,
				"jvm_pool_eden_used_bytes":                80740352,
				"jvm_pool_survivor_committed_bytes":       13631488,
				"jvm_pool_survivor_used_bytes":            12761392,
				"jvm_pool_old_committed_bytes":            202375168,
				"jvm_pool_old_used_bytes":                 146100984,
				"jvm_gc_eden_collections_total":           13,
				"jvm_gc_eden_duration_milliseconds_total": 430,
				"jvm_gc_old_collections_total":            0,
				"jvm_gc_old_duration_milliseconds_total":  0,
				"jvm_uptime_milliseconds":                 146215,
				"open_file_descriptors":                   93,

				"events_in_total":                               11884,
				"events_filtered_total":                         11633,
				"events_out_total":                              11633,
				"events_duration_milliseconds_total":            129011,
				"events_queue_push_duration_milliseconds_total": 126371,

				`pipeline_events_in_total{pipeline="broken"}`:                               0,
				`pipeline_events_filtered_total{pipeline="broken"}`:                         0,
				`pipeline_events_out_total{pipeline="broken"}`:                              0,
				`pipeline_events_duration_milliseconds_total{pipeline="broken"}`:            0,
				`pipeline_events_queue_push_duration_milliseconds_total{pipeline="broken"}`: 0,

				`pipeline_events_in_total{pipeline="logs.eu"}`:                               11751,
				`pipeline_events_filtered_total{pipeline="logs.eu"}`:                         11500,
				`pipeline_events_out_total{pipeline="logs.eu"}`:                              11500,
				`pipeline_events_duration_milliseconds_total{pipeline="logs.eu"}`:            128956,
				`pipeline_events_queue_push_duration_milliseconds_total{pipeline="logs.eu"}`: 126703,

				`pipeline_events_in_total{pipeline="logs_eu"}`:                               129,
				`pipeline_events_filtered_total{pipeline="logs_eu"}`:                         129,
				`pipeline_events_out_total{pipeline="logs_eu"}`:                              129,
				`pipeline_events_duration_milliseconds_total{pipeline="logs_eu"}`:            171,
				`pipeline_events_queue_push_duration_milliseconds_total{pipeline="logs_eu"}`: 19,

				`pipeline_events_in_total{pipeline="main"}`:                               129,
				`pipeline_events_filtered_total{pipeline="main"}`:                         129,
				`pipeline_events_out_total{pipeline="main"}`:                              129,
				`pipeline_events_duration_milliseconds_total{pipeline="main"}`:            265,
				`pipeline_events_queue_push_duration_milliseconds_total{pipeline="main"}`: 9,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/proxy/_node/stats", r.URL.Path)
				_, _ = w.Write(test.stats)
			})
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_PipelineCharts(t *testing.T) {
	// A chart ID ends with the pipeline name. One name extends another, and duration_main is also the end of a chart ID.
	const (
		main         = `"main": {"events": {"in": 1}}`
		mainBackup   = `"main_backup": {"events": {"in": 2}}`
		durationMain = `"duration_main": {"events": {"in": 3}}`
	)

	var pipelines string
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"pipelines": {` + pipelines + `}}`))
	})
	engine := collecttest.NewChartEngine(t, c)

	pipelines = main + "," + mainBackup + "," + durationMain
	charts := make(map[string]map[string]string) // chart contexts by ID, by pipeline
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels["pipeline"] != "" {
			pipeline := a.Labels["pipeline"]
			if charts[pipeline] == nil {
				charts[pipeline] = make(map[string]string)
			}
			charts[pipeline][a.ChartID] = a.Meta.Context
		}
	}
	contexts := slices.Sorted(maps.Values(charts["main"]))
	require.NotEmpty(t, contexts)
	assert.Equal(t, contexts, slices.Sorted(maps.Values(charts["main_backup"])))
	assert.Equal(t, contexts, slices.Sorted(maps.Values(charts["duration_main"])))

	pipelines = mainBackup + "," + durationMain
	var removed []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			removed = append(removed, a.ChartID)
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(charts["main"])), removed)
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		code    int
		body    string
		wantErr string
	}{
		"HTTP error": {
			code:    http.StatusUnauthorized,
			wantErr: "401",
		},
		"not JSON": {
			code:    http.StatusOK,
			body:    "<html></html>",
			wantErr: "error on parsing response",
		},
		"wrong type": {
			code:    http.StatusOK,
			body:    `{"events": {"in": "unknown"}}`,
			wantErr: "error on parsing response",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.code)
				_, _ = w.Write([]byte(test.body))
			})

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)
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

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL + "/proxy"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
