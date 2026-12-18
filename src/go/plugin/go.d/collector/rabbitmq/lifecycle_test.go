// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	"io"
	"maps"
	"math"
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

func TestCollector_AbortAndRecover(t *testing.T) {
	for name, path := range map[string]string{
		"whoami":                   "/api/whoami",
		"definitions":              "/api/definitions",
		"overview":                 "/api/overview",
		"cancelled after overview": "/api/vhosts",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var fail atomic.Bool
			c := testCollector(t, true, func(w http.ResponseWriter, p string) bool {
				if path != p || !fail.Load() {
					return false
				}
				if path == "/api/vhosts" {
					cancel()
				}
				w.WriteHeader(http.StatusServiceUnavailable)
				return true
			})
			engine := collecttest.NewChartEngine(t, c)
			if path == "/api/overview" || path == "/api/vhosts" {
				collecttest.CollectPlan(t, c, engine)
			}
			before := readings(c)
			seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq
			managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			cycle := managed.CycleController()
			fail.Store(true)
			cycle.BeginCycle()
			err := c.Collect(ctx)
			cycle.AbortCycle()
			if path == "/api/vhosts" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.ErrorContains(t, err, path)
			}
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Equal(t, seq, meta.LastSuccessSeq)
			assert.Empty(t, readings(c))
			assert.Equal(t, before, readings(c, metrix.ReadRaw()))
			fail.Store(false)
			assert.Zero(t, gaps(collecttest.CollectPlan(t, c, engine)))
			assert.Equal(t, seq+1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_PartialPoll(t *testing.T) {
	for name, test := range map[string]struct {
		failed  string
		missing []string
	}{
		"nodes":  {failed: "/api/nodes", missing: []string{"node_running", "peer_received", "vhost_running", "queue_publish"}},
		"vhosts": {failed: "/api/vhosts", missing: []string{"vhost_running", "queue_publish"}},
		"queues": {failed: "/api/queues", missing: []string{"queue_publish"}},
	} {
		t.Run(name, func(t *testing.T) {
			var failed atomic.Bool
			c := testCollector(t, true, func(w http.ResponseWriter, p string) bool {
				if !failed.Load() {
					return false
				}
				if p == test.failed {
					// The first row decodes successfully before the next row fails.
					_, _ = io.WriteString(w, `[{"name":"new"},{"name":42}]`)
					return true
				}
				if p == "/api/overview" {
					_, _ = io.WriteString(w, `{"object_totals":{"channels":17}}`)
					return true
				}
				return false
			})
			require.NoError(t, c.Check(t.Context()))
			engine := collecttest.NewChartEngine(t, c)
			failed.Store(true)
			first := collecttest.CollectPlan(t, c, engine)
			values := readings(c)
			assert.Equal(t, []float64{17}, values["overview_channels"])
			for _, key := range test.missing {
				require.NotEmpty(t, values[key], key)
				for _, v := range values[key] {
					assert.True(t, math.IsNaN(v), key)
				}
			}
			if test.failed != "/api/nodes" {
				assert.Equal(t, []float64{1, 1}, values["node_running"])
			}
			if test.failed == "/api/queues" {
				assert.Equal(t, []float64{0, 3}, values["vhost_get"])
			}
			missing := gaps(first)
			require.Positive(t, missing)
			// Outlast both chart expiry and the store's default series retention.
			for range 12 {
				plan := collecttest.CollectPlan(t, c, engine)
				assertOnlyUpdates(t, plan)
				assert.Equal(t, missing, gaps(plan))
			}
			failed.Store(false)
			recovered := collecttest.CollectPlan(t, c, engine)
			assertOnlyUpdates(t, recovered)
			assert.Zero(t, gaps(recovered))
			assert.Equal(t, []float64{0, 0, 0, 3}, readings(c)["queue_get"])
		})
	}
}

func TestCollector_EntityLifecycle(t *testing.T) {
	var phase atomic.Int32
	c := testCollector(t, true, func(w http.ResponseWriter, p string) bool {
		switch phase.Load() {
		case 1:
			switch p {
			case "/api/nodes":
				_, _ = io.WriteString(w, `[{"name":"new","running":true}]`)
			case "/api/vhosts":
				w.WriteHeader(http.StatusBadGateway)
			default:
				return false
			}
		case 2:
			switch p {
			case "/api/nodes", "/api/vhosts", "/api/queues":
				_, _ = io.WriteString(w, "[]")
			default:
				return false
			}
		default:
			return false
		}
		return true
	})
	engine := collecttest.NewChartEngine(t, c)
	initial := chartLabels(collecttest.CollectPlan(t, c, engine))
	dynamic := map[string]map[string]string{}
	for id, labels := range initial {
		if labels["node"] != "" || labels["vhost"] != "" {
			dynamic[id] = labels
		}
	}
	require.NotEmpty(t, dynamic)

	phase.Store(1)
	incomplete := collecttest.CollectPlan(t, c, engine)
	assertOnlyUpdates(t, incomplete)
	for _, a := range incomplete.Actions {
		u, ok := a.(chartengine.UpdateChartAction)
		require.True(t, ok)
		for _, v := range u.Values {
			assert.Equal(t, dynamic[u.ChartID] != nil, v.IsEmpty, u.ChartID)
		}
	}

	phase.Store(2)
	empty := collecttest.CollectPlan(t, c, engine)
	var removed []string
	for _, a := range empty.Actions {
		if v, ok := a.(chartengine.RemoveChartAction); ok {
			removed = append(removed, v.ChartID)
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(dynamic)), removed)
	phase.Store(0)
	returned := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, dynamic, chartLabels(returned))
	assert.Zero(t, gaps(returned))
}

func TestCollector_NodeWithoutPID(t *testing.T) {
	var down atomic.Bool
	c := testCollector(t, false, func(w http.ResponseWriter, p string) bool {
		if p != "/api/nodes" {
			return false
		}
		if down.Load() {
			_, _ = io.WriteString(w, `[{"name":"n","running":false}]`)
		} else {
			_, _ = io.WriteString(w, `[{"name":"n","running":true,"os_pid":"1","uptime":3900,"cluster_links":[{"name":"p","recv_bytes":21}]}]`)
		}
		return true
	})
	engine := collecttest.NewChartEngine(t, c)
	initial := chartLabels(collecttest.CollectPlan(t, c, engine))
	down.Store(true)
	plan := collecttest.CollectPlan(t, c, engine)
	var removed []string
	for _, a := range plan.Actions {
		if r, ok := a.(chartengine.RemoveChartAction); ok {
			removed = append(removed, initial[r.ChartID]["peer"])
		}
	}
	assert.Equal(t, []string{"p"}, removed)
	v := readings(c)
	assert.Equal(t, []float64{1}, v["node_down"])
	assert.Equal(t, []float64{0}, v["node_running"])
	assert.Empty(t, v["peer_received"])
	for _, key := range []string{"node_partition_detected", "node_mem_triggered", "node_disk_triggered", "node_uptime"} {
		require.Len(t, v[key], 1)
		assert.True(t, math.IsNaN(v[key][0]), key)
	}
	for range 12 {
		p := collecttest.CollectPlan(t, c, engine)
		assertOnlyUpdates(t, p)
		assert.Equal(t, gaps(plan), gaps(p))
	}
	down.Store(false)
	assert.Zero(t, gaps(collecttest.CollectPlan(t, c, engine)))
	assert.Equal(t, []float64{3}, readings(c)["node_uptime"])
}

func TestCollector_ConflictingNames(t *testing.T) {
	var reverse atomic.Bool
	c := testCollector(t, false, func(w http.ResponseWriter, path string) bool {
		if path != "/api/vhosts" {
			return false
		}
		a, b := `{"name":"app.one","messages_ready":3}`, `{"name":"app_one","messages_ready":5}`
		if reverse.Load() {
			a, b = b, a
		}
		_, _ = io.WriteString(w, "["+a+","+b+"]")
		return true
	})
	engine := collecttest.NewChartEngine(t, c)
	require.NoError(t, c.Check(t.Context()))
	reverse.Store(true)
	plan := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, []float64{3}, readings(c)["vhost_ready"])
	for _, labels := range chartLabels(plan) {
		if v, ok := labels["vhost"]; ok {
			assert.Equal(t, "app.one", v)
		}
	}
}

func TestCollector_QueueIdentity(t *testing.T) {
	// The node separates queue and vhost names containing underscores.
	// Only the last two rows collide when joined with the node between them.
	c := testCollector(t, true, func(w http.ResponseWriter, path string) bool {
		if path != "/api/queues" {
			return false
		}
		_, _ = io.WriteString(w, `[
			{"name":"q","node":"n","vhost":"a","messages_ready":2},
			{"name":"q","node":"n","vhost":"b","messages_ready":3},
			{"name":"x_vhost_y","node":"n","vhost":"z","messages_ready":5},
			{"name":"x","node":"n","vhost":"y_vhost_z","messages_ready":7},
			{"name":"q_n_r","node":"n","vhost":"s","messages_ready":11},
			{"name":"q","node":"n","vhost":"r_n_s","messages_ready":13}
		]`)
		return true
	})
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.Equal(t, []float64{2, 3, 5, 7, 11}, readings(c)["queue_ready"])
	queues := make(map[string]string)
	for _, labels := range chartLabels(plan) {
		if queue, ok := labels["queue"]; ok {
			queues[labels["vhost"]] = queue
		}
	}
	assert.Equal(t, map[string]string{"a": "q", "b": "q", "z": "x_vhost_y", "y_vhost_z": "x", "s": "q_n_r"}, queues)
}

func TestCollector_BlankIdentityLabels(t *testing.T) {
	c := testCollector(t, true, func(w http.ResponseWriter, path string) bool {
		switch path {
		case "/api/queues":
			_, _ = io.WriteString(w, `[
				{"name":"q","node":"n","vhost":" ","messages_ready":2},
				{"name":"q","node":"n","vhost":"  ","messages_ready":3},
				{"name":"offline","vhost":"/","messages_ready":4},
				{"name":"\u00a0","node":"n","vhost":"v","messages_ready":5},
				{"name":"empty","node":"n","vhost":"v","messages_ready":7}
			]`)
		case "/api/vhosts":
			_, _ = io.WriteString(w, `[{"name":"\u00a0","messages_ready":11},{"name":"'","messages_ready":13}]`)
		default:
			return false
		}
		return true
	})

	// ASCII spaces become underscores. A nonbreaking space renders as an
	// empty component and shares a chart with the literal "empty" component.
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	labels := chartLabels(plan)
	type queueKey struct{ queue, node, vhost string }
	queues := make(map[queueKey]int64)
	vhosts := make(map[string]int64)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		l := labels[update.ChartID]
		for _, value := range update.Values {
			if value.Name != "ready" {
				continue
			}
			if q, ok := l["queue"]; ok {
				assert.Contains(t, l, "node")
				assert.Contains(t, l, "vhost")
				queues[queueKey{q, l["node"], l["vhost"]}] = value.Int64
			} else if v, ok := l["vhost"]; ok {
				vhosts[v] = value.Int64
			}
		}
	}
	assert.Equal(t, map[queueKey]int64{
		{"q", "n", " "}:      2,
		{"q", "n", "  "}:     3,
		{"offline", "", "/"}: 4,
		{"\u00a0", "n", "v"}: 5,
	}, queues)
	assert.Equal(t, map[string]int64{"\u00a0": 11}, vhosts)
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	require.NotEmpty(t, plan.Actions)
	for _, a := range plan.Actions {
		assert.IsType(t, chartengine.UpdateChartAction{}, a)
	}
}
