// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
			wantErr: "url",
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
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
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
	data := readFile(t, "testdata/stats.json")
	c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/proxy/_node/stats", r.URL.Path)
		_, _ = w.Write(data)
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"jvm_threads":                               28,
		"jvm_heap_used_percent":                     35,
		"jvm_heap_committed_bytes":                  528154624,
		"jvm_heap_used_bytes":                       189973480,
		"jvm_eden_committed_bytes":                  69795840,
		"jvm_eden_used_bytes":                       2600120,
		"jvm_survivor_committed_bytes":              8716288,
		"jvm_survivor_used_bytes":                   1428536,
		"jvm_old_committed_bytes":                   449642496,
		"jvm_old_used_bytes":                        185944824,
		"jvm_gc_eden_collections_total":             5796,
		"jvm_gc_eden_collection_milliseconds_total": 45008,
		"jvm_gc_old_collections_total":              7,
		"jvm_gc_old_collection_milliseconds_total":  3263,
		"jvm_uptime_milliseconds":                   699809475,
		"open_file_descriptors":                     101,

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
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

// The fixture has identical node and pipeline counters. Distinct totals also
// verify that the node measurements do not come from summing pipelines.
func TestCollector_EventCounters(t *testing.T) {
	const data = `{
		"events":{"in":51,"filtered":42,"out":33,"duration_in_millis":24,"queue_push_duration_in_millis":15},
		"pipelines":{
			"main":{"events":{"in":11,"filtered":10,"out":9,"duration_in_millis":8,"queue_push_duration_in_millis":7}}
		}
	}`
	c := newTestCollector(t, replies(t, data))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Subset(t, got, map[string]float64{
		"events_in_total":                               51,
		"events_filtered_total":                         42,
		"events_out_total":                              33,
		"events_duration_milliseconds_total":            24,
		"events_queue_push_duration_milliseconds_total": 15,

		`pipeline_events_in_total{pipeline="main"}`:                               11,
		`pipeline_events_filtered_total{pipeline="main"}`:                         10,
		`pipeline_events_out_total{pipeline="main"}`:                              9,
		`pipeline_events_duration_milliseconds_total{pipeline="main"}`:            8,
		`pipeline_events_queue_push_duration_milliseconds_total{pipeline="main"}`: 7,
	})
}

func TestCollector_Errors(t *testing.T) {
	const badCounter = `{"events":{"in":"unknown"}}`
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"invalid JSON": {
			handler: replies(t, "not JSON", "not JSON"),
			wantErr: "parsing response",
		},
		"invalid event counter": {
			handler: replies(t, badCounter, badCounter),
			wantErr: "parsing response",
		},
		"not found": {
			handler: http.NotFound,
			wantErr: "404",
		},
		"connection refused": {
			wantErr: "HTTP request",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)

			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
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

func TestCollector_FailedFirstPoll(t *testing.T) {
	data := readFile(t, "testdata/stats.json")
	c := newTestCollector(t, replies(t, string(data), "bad response", `{"events":{"in":42}}`))
	require.NoError(t, c.Check(t.Context()))

	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.Error(t, c.Collect(t.Context()))
	cycle.AbortCycle()
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, float64(42), got["events_in_total"])
	assert.NotContains(t, got, `pipeline_events_in_total{pipeline="pipeline-1"}`)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	if handler == nil { // Exercise connection refusal on a port allocated by the OS.
		srv.Close()
	}

	c := New()
	c.URL = srv.URL + "/proxy"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func replies(t *testing.T, bodies ...string) http.HandlerFunc {
	queue := make(chan string, len(bodies))
	for _, body := range bodies {
		queue <- body
	}
	close(queue)
	return func(w http.ResponseWriter, _ *http.Request) {
		body, ok := <-queue
		if !ok {
			t.Error("unexpected node stats request")
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(body))
	}
}
