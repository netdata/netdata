// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"defaults":    {},
		"missing URL": {prepare: func(c *Collector) { c.URL = "" }, wantErr: "url not set"},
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
				assert.ErrorContains(t, err, test.wantErr)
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
	// Original stats sample: https://github.com/netdata/netdata/issues/2413#issuecomment-500867044
	data, err := os.ReadFile("testdata/stats.json")
	require.NoError(t, err)
	want := map[string]float64{
		"consistent_get_time_100":          1,
		"consistent_get_time_95":           1,
		"consistent_get_time_99":           1,
		"consistent_get_time_mean":         1,
		"consistent_get_time_median":       1,
		"consistent_gets_total":            1,
		"consistent_put_time_100":          1,
		"consistent_put_time_95":           1,
		"consistent_put_time_99":           1,
		"consistent_put_time_mean":         1,
		"consistent_put_time_median":       1,
		"consistent_puts_total":            1,
		"index_fsm_active":                 1,
		"list_fsm_active":                  1,
		"memory_processes":                 274468041,
		"memory_processes_used":            274337336,
		"node_get_fsm_active":              1,
		"node_get_fsm_objsize_100":         1037,
		"node_get_fsm_objsize_95":          1,
		"node_get_fsm_objsize_99":          1025,
		"node_get_fsm_objsize_mean":        791,
		"node_get_fsm_objsize_median":      669,
		"node_get_fsm_rejected":            1,
		"node_get_fsm_siblings_100":        1,
		"node_get_fsm_siblings_95":         1,
		"node_get_fsm_siblings_99":         1,
		"node_get_fsm_siblings_mean":       1,
		"node_get_fsm_siblings_median":     1,
		"node_get_fsm_time_100":            678351,
		"node_get_fsm_time_95":             1,
		"node_get_fsm_time_99":             10148,
		"node_get_fsm_time_mean":           2161,
		"node_get_fsm_time_median":         1022,
		"node_gets_total":                  422626,
		"node_put_fsm_active":              1,
		"node_put_fsm_rejected":            1,
		"node_put_fsm_time_100":            1049568,
		"node_put_fsm_time_95":             19609,
		"node_put_fsm_time_99":             37735,
		"node_put_fsm_time_mean":           11828,
		"node_put_fsm_time_median":         5017,
		"node_puts_total":                  490965,
		"object_counter_merge_time_100":    1,
		"object_counter_merge_time_95":     1,
		"object_counter_merge_time_99":     1,
		"object_counter_merge_time_mean":   1,
		"object_counter_merge_time_median": 1,
		"object_map_merge_time_100":        1,
		"object_map_merge_time_95":         1,
		"object_map_merge_time_99":         1,
		"object_map_merge_time_mean":       1,
		"object_map_merge_time_median":     1,
		"object_set_merge_time_100":        1,
		"object_set_merge_time_95":         1,
		"object_set_merge_time_99":         1,
		"object_set_merge_time_mean":       1,
		"object_set_merge_time_median":     1,
		"pbc_active":                       46,
		"read_repairs":                     1,
		"sys_process_count":                2169,
		"vnode_counter_update_total":       1,
		"vnode_map_update_total":           1,
		"vnode_set_update_total":           1,
	}

	// The Riak KV fixture omits Search. Exercise those fields with distinct readings too.
	withSearch := map[string]float64{
		"search_query_throughput_count":   300,
		"search_index_throughput_count":   301,
		"search_query_latency_min":        302,
		"search_query_latency_median":     303,
		"search_query_latency_95":         304,
		"search_query_latency_99":         305,
		"search_query_latency_999":        306,
		"search_query_latency_max":        307,
		"search_index_latency_min":        308,
		"search_index_latency_median":     309,
		"search_index_latency_95":         310,
		"search_index_latency_99":         311,
		"search_index_latency_999":        312,
		"search_index_latency_max":        313,
		"riak_search_vnodeq_mean":         314,
		"riak_search_vnodeq_median":       315,
		"riak_search_vnodeq_95":           316,
		"riak_search_vnodeq_99":           317,
		"riak_search_vnodeq_100":          318,
		"search_index_fail_count":         319,
		"search_index_bad_entry_count":    320,
		"search_index_extract_fail_count": 321,
	}
	maps.Copy(withSearch, want)
	full, err := json.Marshal(withSearch)
	require.NoError(t, err)

	tests := map[string]struct {
		data []byte
		want map[string]float64
	}{
		"Riak KV":     {data: data, want: want},
		"with Search": {data: full, want: withSearch},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/stats", r.URL.Path)
				_, _ = w.Write(test.data)
			})
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			got := make(map[string]float64)
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(_ string, labels metrix.LabelView, value float64) {
					field, ok := labels.Get(metrix.MeasureSetFieldLabel)
					require.True(t, ok)
					got[field] = value
				})
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			// Each supported reading must reach the Agent exactly once, including optional statistics.
			var samples []int64
			for _, action := range plan.Actions {
				update, ok := action.(chartengine.UpdateChartAction)
				if !ok {
					continue
				}
				for _, v := range update.Values {
					assert.False(t, v.IsEmpty)
					samples = append(samples, v.Int64)
				}
			}
			var expected []int64
			for _, value := range test.want {
				expected = append(expected, int64(value))
			}
			assert.ElementsMatch(t, expected, samples)
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		handler http.HandlerFunc
		wantErr string
	}{
		"connection refused": {wantErr: "HTTP request"},
		"disabled stats":     {handler: http.NotFound, wantErr: "riak_kv_stat is not enabled"},
		"invalid JSON":       {handler: statsReplies("bad", "bad"), wantErr: "parsing response"},
		"no stats":           {handler: statsReplies("{}", "{}"), wantErr: "no stats"},
		"unknown or null fields": {
			handler: statsReplies(`{"other":1}`, `{"node_gets_total":null}`),
			wantErr: "no stats",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.handler)
			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, http.NotFound)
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

func TestCollector_CollectRecovery(t *testing.T) {
	c := newTestCollector(t, statsReplies(
		`{"node_gets_total":7}`,
		`{"node_gets_total":8,"node_puts_total":"bad"}`,
		`{"node_gets_total":0,"node_puts_total":9}`,
	))
	// Collection without an earlier Check also discovers the supported fields.
	first, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	const key = `stats_node_gets_total{measure_field="node_gets_total"}`
	require.Equal(t, map[string]float64{key: 7}, first)
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "parsing response")
	raw := c.MetricStore().Read(metrix.ReadRaw())
	assert.Equal(t, metrix.CollectStatusFailed, raw.CollectMeta().LastAttemptStatus)
	previous, ok := raw.MeasureSet("stats", nil)
	require.True(t, ok)
	assert.Equal(t, []float64{7}, previous.Values)

	recovered, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{key: 0}, recovered)
}

func TestCollector_NullReading(t *testing.T) {
	c := newTestCollector(t, statsReplies(
		`{"node_gets_total":1}`,
		`{"node_gets_total":null,"node_puts_total":2}`,
	))
	require.NoError(t, c.Check(t.Context()))
	// The only number is a field absent at detection. It must not replace the missing reading.
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	var gaps []string
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				assert.True(t, v.IsEmpty)
				gaps = append(gaps, v.Name)
			}
		}
	}
	assert.NotEmpty(t, gaps)
}

func TestCollector_DetectedFields(t *testing.T) {
	// Only the probe sees the throughput counter until it returns as a measured zero.
	replies := []string{`{"node_gets_total":5,"sys_process_count":2}`}
	// Keep the counter absent past both chart expiry and metric retention.
	const missingPolls = 12
	for range missingPolls {
		replies = append(replies, `{"node_puts_total":99,"sys_process_count":3}`)
	}
	replies = append(replies, `{"node_gets_total":0,"sys_process_count":4}`)
	c := newTestCollector(t, statsReplies(replies...))
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	var firstGaps []string
	for i := range missingPolls + 1 {
		var gaps, zeros []string
		var readings []int64
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction, chartengine.CreateDimensionAction:
				require.Zero(t, i, "chart or dimension recreated")
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					switch {
					case v.IsEmpty:
						gaps = append(gaps, a.ChartID+"/"+v.Name)
					case v.Int64 == 0:
						zeros = append(zeros, a.ChartID+"/"+v.Name)
					default:
						readings = append(readings, v.Int64)
					}
				}
			default:
				t.Fatalf("unexpected chart change %T", a)
			}
		}
		if i == 0 {
			require.NotEmpty(t, gaps)
			firstGaps = gaps
		}
		if i < missingPolls {
			assert.ElementsMatch(t, firstGaps, gaps)
			assert.Empty(t, zeros)
			assert.Equal(t, []int64{3}, readings)
		} else {
			assert.Empty(t, gaps)
			assert.ElementsMatch(t, firstGaps, zeros)
			assert.Equal(t, []int64{4}, readings)
		}
	}
}

func statsReplies(bodies ...string) http.HandlerFunc {
	replies := make(chan string, len(bodies))
	for _, body := range bodies {
		replies <- body
	}
	close(replies)
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, <-replies)
	}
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
	c.URL = srv.URL + "/stats"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
