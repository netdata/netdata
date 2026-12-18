// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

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

func TestCollector_QueueTypeChange(t *testing.T) {
	// A queue changes type only when it is deleted and declared again. When that happens between two polls, the queue
	// keeps its identity, and its charts must take the new type label.
	var queueType atomic.Value
	queueType.Store("classic")
	c := testCollector(t, true, func(w http.ResponseWriter, path string) bool {
		if path != "/api/queues" {
			return false
		}
		_, _ = fmt.Fprintf(w, `[{"name":"q","node":"n","vhost":"v","type":%q,"messages_ready":2}]`, queueType.Load())
		return true
	})
	engine := collecttest.NewChartEngine(t, c)
	var queueCharts []string
	for id, labels := range chartLabels(collecttest.CollectPlan(t, c, engine)) {
		if labels["queue"] == "q" {
			assert.Equal(t, "classic", labels["type"], id)
			queueCharts = append(queueCharts, id)
		}
	}
	require.NotEmpty(t, queueCharts)

	queueType.Store("quorum")
	plan := collecttest.CollectPlan(t, c, engine)
	types := map[string]string{}
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.UpdateChartLabelsAction:
			types[a.ChartID] = a.Labels["type"]
		case chartengine.CreateChartAction, chartengine.RemoveChartAction:
			t.Errorf("unexpected %T", a)
		}
	}
	for _, id := range queueCharts {
		assert.Equal(t, "quorum", types[id], id)
	}
	assert.Equal(t, []float64{2}, readings(c)["queue_ready"])
	assert.Zero(t, gaps(plan))
}
