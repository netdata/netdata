// SPDX-License-Identifier: GPL-3.0-or-later

package nats

import (
	"context"
	"io"
	"maps"
	"math"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_AbortAndRecover(t *testing.T) {
	for name, tc := range map[string]struct {
		path, body string
		cancel     bool
	}{
		"no server labels yet":   {path: "/varz"},
		"malformed health":       {path: "/healthz", body: "invalid"},
		"health request fails":   {path: "/healthz"},
		"cancelled after health": {path: "/leafz", cancel: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var fail atomic.Bool
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
				if !fail.Load() || r.URL.Path != tc.path {
					return false
				}
				if tc.cancel {
					cancel()
				}
				if tc.body == "" {
					w.WriteHeader(http.StatusNotFound)
				} else {
					_, _ = io.WriteString(w, tc.body)
				}
				return true
			})
			engine := collecttest.NewChartEngine(t, c)
			if tc.path != "/varz" {
				collecttest.CollectPlan(t, c, engine)
			}
			before := samples(c)
			seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq
			fail.Store(true)
			if !tc.cancel {
				require.Error(t, c.Check(t.Context()))
			}
			managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			cycle := managed.CycleController()
			cycle.BeginCycle()
			err := c.Collect(ctx)
			cycle.AbortCycle()
			require.Error(t, err)
			if tc.cancel {
				require.ErrorIs(t, err, context.Canceled)
			}
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Equal(t, seq, meta.LastSuccessSeq)
			assert.Empty(t, samples(c))
			assert.Equal(t, before, samples(c, metrix.ReadRaw()))
			fail.Store(false)
			collecttest.CollectPlan(t, c, engine)
			assert.Equal(t, seq+1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_PartialPoll(t *testing.T) {
	for path, tc := range map[string]struct {
		last, missing string
	}{
		"/varz":     {last: "health_status:ok", missing: "server_connections"},
		"/accstatz": {last: "server_connections", missing: "account_connections"},
		"/routez":   {last: "account_connections", missing: "route_in_bytes"},
		"/gatewayz": {last: "route_in_bytes", missing: "outbound_in_bytes"},
		"/leafz":    {last: "inbound_uptime", missing: "leaf_out_bytes"},
		"/jsz":      {last: "leaf_rtt", missing: "jetstream_enabled"},
	} {
		t.Run(path, func(t *testing.T) {
			var fail atomic.Bool
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
				if !fail.Load() || r.URL.Path != path {
					return false
				}
				if path == "/routez" {
					_, _ = io.WriteString(w, "null")
				} else if path == "/accstatz" {
					// Decoding populated one known account before hitting the invalid second row.
					_, _ = io.WriteString(w, `{"account_statz":[{"acc":"default","conns":123},{"conns":"bad"}]}`)
				} else {
					w.WriteHeader(http.StatusBadGateway)
				}
				return true
			})
			require.NoError(t, c.Check(t.Context()))
			engine := collecttest.NewChartEngine(t, c)
			fail.Store(true)
			require.Error(t, c.Check(t.Context()))
			first := collecttest.CollectPlan(t, c, engine)
			got := samples(c)
			require.NotEmpty(t, got[tc.last])
			for _, v := range got[tc.last] {
				assert.False(t, math.IsNaN(v))
			}
			for _, key := range []string{tc.missing, "jetstream_enabled", "jetstream_streams"} {
				require.NotEmpty(t, got[key])
				for _, v := range got[key] {
					assert.True(t, math.IsNaN(v), key)
				}
			}
			wantGaps := gaps(first)
			require.NotEmpty(t, wantGaps)
			// Outlast both chart expiry and the store's series retention.
			for range 12 {
				plan := collecttest.CollectPlan(t, c, engine)
				assertOnlyUpdates(t, plan)
				assert.Equal(t, wantGaps, gaps(plan))
			}
			fail.Store(false)
			recovered := collecttest.CollectPlan(t, c, engine)
			assertOnlyUpdates(t, recovered)
			assert.Empty(t, gaps(recovered))
			assert.Equal(t, []float64{198}, samples(c)["jetstream_streams"])
		})
	}
}

func TestCollector_EntityLifecycle(t *testing.T) {
	var phase atomic.Int32
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch phase.Load() {
		case 1:
			switch r.URL.Path {
			case "/accstatz":
				_, _ = io.WriteString(w, `{"account_statz":[{"acc":"new"},{"acc":"default","conns":17}]}`)
			case "/routez":
				w.WriteHeader(http.StatusServiceUnavailable)
			default:
				return false
			}
		case 2:
			switch r.URL.Path {
			case "/accstatz", "/routez", "/gatewayz", "/leafz":
				_, _ = io.WriteString(w, "{}")
			default:
				return false
			}
		default:
			return false
		}
		return true
	})
	engine := collecttest.NewChartEngine(t, c)
	initial := collecttest.CollectPlan(t, c, engine)
	entities := map[string]map[string]string{}
	for _, a := range initial.Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok {
			for _, key := range []string{"account", "route_id", "cid", "port"} {
				if _, ok := ch.Labels[key]; ok {
					entities[ch.ChartID] = ch.Labels
				}
			}
		}
	}
	require.NotEmpty(t, entities)

	phase.Store(1)
	assertOnlyUpdates(t, collecttest.CollectPlan(t, c, engine))
	readings := samples(c)["account_connections"]
	require.Len(t, readings, 3)
	assert.True(t, math.IsNaN(readings[0]) && math.IsNaN(readings[1]))
	assert.Equal(t, 17.0, readings[2])

	phase.Store(2)
	removed := map[string]map[string]string{}
	for _, a := range collecttest.CollectPlan(t, c, engine).Actions {
		if ch, ok := a.(chartengine.RemoveChartAction); ok {
			removed[ch.ChartID] = entities[ch.ChartID]
		}
	}
	assert.Equal(t, entities, removed)
	for range 12 {
		assertOnlyUpdates(t, collecttest.CollectPlan(t, c, engine))
	}
	phase.Store(0)
	returned := map[string]map[string]string{}
	for _, a := range collecttest.CollectPlan(t, c, engine).Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok {
			returned[ch.ChartID] = ch.Labels
		}
	}
	assert.Equal(t, entities, returned)
}

func TestCollector_ServerRestart(t *testing.T) {
	for name, failingPath := range map[string]string{
		"complete poll": "",
		"partial poll":  urlPathAccstatz,
	} {
		t.Run(name, func(t *testing.T) {
			var restarted atomic.Bool
			c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
				if !restarted.Load() {
					return false
				}
				switch r.URL.Path {
				case urlPathVarz:
					_, _ = io.WriteString(w, `{"server_id":"new-id","server_name":"new-name","cluster":{"name":"new"}}`)
				case failingPath:
					w.WriteHeader(http.StatusServiceUnavailable)
				default:
					return false
				}
				return true
			})
			engine := collecttest.NewChartEngine(t, c)
			want := map[string]map[string]string{}
			for _, a := range collecttest.CollectPlan(t, c, engine).Actions {
				if ch, ok := a.(chartengine.CreateChartAction); ok {
					labels := maps.Clone(ch.Labels)
					labels["server_id"], labels["server_name"], labels["cluster_name"] = "new-id", "new-name", "new"
					want[ch.ChartID] = labels
				}
			}
			require.NotEmpty(t, want)

			restarted.Store(true)
			got := map[string]map[string]string{}
			for _, a := range collecttest.CollectPlan(t, c, engine).Actions {
				switch a := a.(type) {
				case chartengine.UpdateChartLabelsAction:
					got[a.ChartID] = a.Labels
				case chartengine.UpdateChartAction:
				default:
					assert.Failf(t, "the restart must keep every chart", "unexpected %T", a)
				}
			}
			assert.Equal(t, want, got)
			assertOnlyUpdates(t, collecttest.CollectPlan(t, c, engine))
		})
	}
}

func TestCollector_AccountIdentity(t *testing.T) {
	c := testCollector(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/accstatz" {
			return false
		}
		_, _ = io.WriteString(w, `{"account_statz":[{"acc":"x"},{"acc":"rate_x"},{"acc":"other"}]}`)
		return true
	})
	contexts := map[string][]string{}
	for _, a := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok && ch.Labels["port"] == "" {
			if account := ch.Labels["account"]; account != "" {
				contexts[account] = append(contexts[account], ch.Meta.Context)
			}
		}
	}
	require.NotEmpty(t, contexts["other"])
	assert.ElementsMatch(t, contexts["other"], contexts["x"])
	assert.ElementsMatch(t, contexts["other"], contexts["rate_x"])
}

func gaps(plan chartengine.Plan) map[string][]string {
	out := map[string][]string{}
	for _, a := range plan.Actions {
		if update, ok := a.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				if v.IsEmpty {
					out[update.ChartID] = append(out[update.ChartID], v.Name)
				}
			}
		}
	}
	return out
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	require.NotEmpty(t, plan.Actions)
	for _, a := range plan.Actions {
		require.Equal(t, chartengine.ActionUpdateChart, a.Kind())
	}
}
