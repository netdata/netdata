// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_EndpointGaps(t *testing.T) {
	// The same engine must keep definitions discovered by Check, even if an endpoint
	// is missing on the first scheduled poll and past the store's retention window.
	for name, tt := range map[string]struct {
		available string
		body      []byte
	}{
		"only cluster health": {urlPathClusterHealth, dataVer842ClusterHealth},
		"only indices":        {urlPathIndicesStats, dataVer842CatIndicesStats},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.CollectIndicesStats = true
			var partial atomic.Bool
			var infoCalls atomic.Int32
			testServer(t, c, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/" {
					infoCalls.Add(1)
					_, _ = w.Write(dataVer842Info)
					return
				}
				if partial.Load() {
					if r.URL.Path == tt.available {
						_, _ = w.Write(tt.body)
					} else {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
					}
					return
				}
				serveStats(w, r)
			})
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			engine := collecttest.NewChartEngine(t, c)
			partial.Store(true)
			var first map[string]bool
			for i := range 12 {
				plan := collecttest.CollectPlan(t, c, engine)
				states := chartGaps(t, plan)
				if i == 0 {
					first = states
					gaps := slices.Collect(maps.Values(first))
					require.Contains(t, gaps, true)
					require.Contains(t, gaps, false)
				} else {
					require.Equal(t, first, states)
				}
				for _, a := range plan.Actions {
					if _, ok := a.(chartengine.RemoveChartAction); ok {
						t.Fatal("unavailable endpoint retired charts")
					}
				}
			}
			partial.Store(false)
			plan := collecttest.CollectPlan(t, c, engine)
			recovered := chartGaps(t, plan)
			require.Len(t, recovered, len(first))
			for id := range first {
				require.Contains(t, recovered, id)
				assert.False(t, recovered[id])
			}
			for _, a := range plan.Actions {
				if _, ok := a.(chartengine.CreateChartAction); ok {
					t.Fatal("recovery recreated a chart")
				}
			}
			assert.EqualValues(t, 1, infoCalls.Load())
		})
	}
}

// Return true for a gap and reject partial updates within one endpoint's chart.
func chartGaps(t *testing.T, plan chartengine.Plan) map[string]bool {
	t.Helper()
	gaps := make(map[string]bool)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			require.NotEmpty(t, a.Values)
			gaps[a.ChartID] = a.Values[0].IsEmpty
			for _, v := range a.Values {
				require.Equal(t, gaps[a.ChartID], v.IsEmpty, a.ChartID)
			}
		}
	}
	return gaps
}

func TestCollector_Inventory(t *testing.T) {
	for name, tt := range map[string]struct{ path, label, both, empty, one string }{
		"same-name nodes": {
			path:  urlPathNodesStats,
			label: "node_id",
			both:  `{"nodes":{"a":{"name":"same","host":"same"},"b":{"name":"same","host":"same"}}}`,
			empty: `{"nodes":{}}`,
			one:   `{"nodes":{"a":{"name":"same","host":"same"}}}`,
		},
		"local indices": {
			path:  urlPathIndicesStats,
			label: "index",
			both:  `[{"index":"a"},{"index":"b"}]`,
			empty: `[{"index":".system"}]`,
			one:   `[{"index":"a"}]`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var body atomic.Value
			body.Store(tt.both)
			c := New()
			c.ClusterMode = tt.path == urlPathNodesStats
			c.CollectNodeStats = c.ClusterMode
			c.CollectIndicesStats = true
			c.CollectClusterStats = false
			testServer(t, c, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					_, _ = w.Write(dataVer842Info)
				case urlPathClusterHealth:
					_, _ = w.Write(dataVer842ClusterHealth)
				case tt.path:
					if tt.path == urlPathIndicesStats {
						assert.Equal(t, "local=true&format=json&bytes=b", r.URL.RawQuery)
					}
					_, _ = fmt.Fprint(w, body.Load())
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			engine := collecttest.NewChartEngine(t, c)
			collect := func() chartengine.Plan { return collecttest.CollectPlan(t, c, engine) }
			byMember := make(map[string]map[string]string)
			for _, a := range collect().Actions {
				if ch, ok := a.(chartengine.CreateChartAction); ok {
					id, ok := ch.Labels[tt.label]
					if !ok {
						continue
					}
					if byMember[id] == nil {
						byMember[id] = make(map[string]string)
					}
					byMember[id][ch.Meta.Context] = ch.ChartID
				}
			}
			require.NotEmpty(t, byMember["a"])
			require.Len(t, byMember, 2)
			require.Len(t, byMember["b"], len(byMember["a"]))
			for ctx, id := range byMember["a"] {
				require.Contains(t, byMember["b"], ctx)
				assert.NotEqual(t, id, byMember["b"][ctx])
			}
			body.Store(tt.empty)
			gaps := chartGaps(t, collect())
			for _, charts := range byMember {
				for _, id := range charts {
					assert.True(t, gaps[id], id)
				}
			}
			body.Store(tt.one)
			var removed []string
			for _, a := range collect().Actions {
				if ch, ok := a.(chartengine.RemoveChartAction); ok {
					removed = append(removed, ch.ChartID)
				}
			}
			assert.ElementsMatch(t, slices.Collect(maps.Values(byMember["b"])), removed)
			body.Store(tt.both)
			var created []string
			for _, a := range collect().Actions {
				if ch, ok := a.(chartengine.CreateChartAction); ok {
					created = append(created, ch.ChartID)
				}
			}
			assert.ElementsMatch(t, removed, created)
		})
	}
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c := New()
	var failed atomic.Bool
	testServer(t, c, func(w http.ResponseWriter, r *http.Request) {
		if failed.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		serveStats(w, r)
	})
	engine := collecttest.NewChartEngine(t, c)
	first := chartGaps(t, collecttest.CollectPlan(t, c, engine))
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := store.CycleController()
	for _, cancelled := range []bool{false, true} {
		failed.Store(!cancelled)
		ctx, cancel := context.WithCancel(t.Context())
		if cancelled {
			cancel()
		}
		cc.BeginCycle()
		err := c.Collect(ctx)
		cancel()
		require.Error(t, err)
		if cancelled {
			require.ErrorIs(t, err, context.Canceled)
		}
		cc.AbortCycle()
		meta := store.Read().CollectMeta()
		assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
		assert.EqualValues(t, 1, meta.LastSuccessSeq)
	}
	assert.Equal(t, first, chartGaps(t, collecttest.CollectPlan(t, c, engine)))
}

func TestCollector_HealthAndIndexValues(t *testing.T) {
	for status, want := range map[string][]float64{
		"green":   {1, 0, 0},
		"red":     {0, 1, 0},
		"yellow":  {0, 0, 1},
		"unknown": {0, 0, 0},
	} {
		t.Run(status, func(t *testing.T) {
			c := New()
			c.CollectNodeStats = false
			c.CollectIndicesStats = true
			testServer(t, c, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					_, _ = w.Write(dataVer842Info)
				case urlPathClusterHealth:
					_, _ = fmt.Fprintf(w, `{"status":%q}`, status)
				case urlPathClusterStats:
					_, _ = fmt.Fprint(w, `{"indices":{"shards":{"replication":1.75}}}`)
				case urlPathIndicesStats:
					_, _ = fmt.Fprintf(
						w,
						`[{"health":%q,"index":"events","pri":"3","rep":"2","docs.count":"3","store.size":"5497558138880"}]`,
						status,
					)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			values := map[string]float64{}
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(name string, _ metrix.LabelView, v float64) { values[name] = v })
			for _, prefix := range []string{"cluster_health_status_", "index_health_"} {
				for i, color := range []string{"green", "red", "yellow"} {
					require.Contains(t, values, prefix+color)
					assert.Equal(t, want[i], values[prefix+color])
				}
			}
			assert.Equal(t, 5497558138880.0, values["index_store_size_in_bytes"]) // 5 TiB, above the 32-bit int range
			assert.Equal(t, 9.0, values["index_shards_count"])
			assert.Equal(t, 1.0, values["cluster_stats_indices_shards_replication"])
		})
	}
}

func TestCollector_InFlightRequestsBreaker(t *testing.T) {
	// The products name the breaker differently in the node statistics.
	for product, key := range map[string]string{
		"Elasticsearch": "inflight_requests",
		"OpenSearch":    "in_flight_requests",
	} {
		t.Run(product, func(t *testing.T) {
			c := New()
			c.CollectClusterHealth = false
			c.CollectClusterStats = false
			testServer(t, c, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/":
					_, _ = w.Write(dataVer842Info)
				case urlPathLocalNodeStats:
					_, _ = fmt.Fprintf(w, `{"nodes":{"n1":{"name":"node-1","breakers":{%q:{"tripped":3}}}}}`, key)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
				}
			})
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			values := map[string]float64{}
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(name string, _ metrix.LabelView, v float64) { values[name] = v })
			require.Contains(t, values, "node_breakers_in_flight_requests_tripped")
			assert.Equal(t, 3.0, values["node_breakers_in_flight_requests_tripped"])
		})
	}
}
