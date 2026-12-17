// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The charts of an entity have gaps while its command fails, and go at the first reply that no longer lists it.
func TestCollector_ChartLifecycle(t *testing.T) {
	tests := map[string]struct {
		conn   *mockConn
		label  string
		entity string
		method string
		remove func(*mockConn)
	}{
		"database whose name starts another name": {
			conn: func() *mockConn {
				m := newMockStandalone()
				m.databases = []string{"db", "db_archive"}
				return m
			}(),
			label:  "database",
			entity: "db",
			method: "listDatabaseNames",
			remove: func(m *mockConn) { m.databases = []string{"db_archive"} },
		},
		"replica set member": {
			conn:   newMockReplicaSet(),
			label:  "repl_set_member",
			entity: testSecondary,
			method: "replSetGetStatus",
			remove: func(m *mockConn) {
				m.editReplicaSet = func(s *documentReplSetStatus) { s.Members = s.Members[:1] }
			},
		},
		"shard": {
			conn:   newMockMongos(),
			label:  "shard_id",
			entity: "shard1",
			method: "shardChunks",
			remove: func(m *mockConn) { delete(m.chunks, "shard1") },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := newTestCollector(t, test.conn)
			require.NoError(t, collr.Check(t.Context()))
			engine := collecttest.NewChartEngine(t, collr)

			charts := createdCharts(collecttest.CollectPlan(t, collr, engine), test.label, test.entity)
			require.NotEmpty(t, charts)

			test.conn.failing[test.method] = true
			// Longer than the metric store keeps a series and a chart lives without one by default.
			for range 12 {
				plan := collecttest.CollectPlan(t, collr, engine)
				assertNoChartChanges(t, plan)
				assert.Subset(t, gapCharts(plan), charts)
			}

			test.conn.failing[test.method] = false
			test.remove(test.conn)
			assert.ElementsMatch(t, charts, removedCharts(collecttest.CollectPlan(t, collr, engine)))
		})
	}
}

// After an election the connection may reach another member, which swaps the member that replies and its peer.
func TestCollector_ChartsAfterElection(t *testing.T) {
	conn := newMockReplicaSet()
	collr := newTestCollector(t, conn)
	engine := collecttest.NewChartEngine(t, collr)
	collecttest.CollectPlan(t, collr, engine)
	peerMetrics := []string{"peer_uptime", "peer_heartbeat_latency", "peer_ping_rtt"}

	swapNames := func(s *documentReplSetStatus) {
		s.Members[0].Name, s.Members[1].Name = s.Members[1].Name, s.Members[0].Name
	}
	conn.editReplicaSet = swapNames
	assertNoChartChanges(t, collecttest.CollectPlan(t, collr, engine))

	newPrimary := seriesOf(collr, "repl_set_member", testSecondary)
	assert.Equal(t, float64(1), newPrimary["member_primary"])
	oldPrimary := seriesOf(collr, "repl_set_member", testPrimary)
	assert.Equal(t, float64(1), oldPrimary["member_secondary"])
	for _, name := range peerMetrics {
		assert.True(t, math.IsNaN(newPrimary[name]), name)
		assert.NotContains(t, oldPrimary, name)
	}

	// A member that leaves and returns gets the charts of its role at that time.
	conn.editReplicaSet = func(s *documentReplSetStatus) { s.Members = nil }
	collecttest.CollectPlan(t, collr, engine)
	conn.editReplicaSet = swapNames
	collecttest.CollectPlan(t, collr, engine)

	for _, name := range peerMetrics {
		assert.NotContains(t, seriesOf(collr, "repl_set_member", testSecondary), name)
		assert.Contains(t, seriesOf(collr, "repl_set_member", testPrimary), name)
	}
}

// Most totals are gauges, so a chart of a rate shows the total unless the template sets the incremental algorithm.
func TestCollector_RateChartsAreIncremental(t *testing.T) {
	for name, conn := range map[string]*mockConn{
		"replica set member": newMockReplicaSet(),
		"mongos":             newMockMongos(),
	} {
		t.Run(name, func(t *testing.T) {
			collr := newTestCollector(t, conn)
			plan := collecttest.CollectPlan(t, collr, collecttest.NewChartEngine(t, collr))

			var rates int
			for _, action := range plan.Actions {
				dim, ok := action.(chartengine.CreateDimensionAction)
				if !ok || !strings.HasSuffix(dim.ChartMeta.Units, "/s") {
					continue
				}
				rates++
				assert.EqualValues(t, "incremental", dim.Algorithm, "%s: %s", dim.ChartID, dim.Name)
			}
			assert.NotZero(t, rates)
		})
	}
}

func createdCharts(plan chartengine.Plan, label, value string) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels[label] == value {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

func removedCharts(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

// gapCharts returns the charts updated without a value in any dimension.
func gapCharts(plan chartengine.Plan) []string {
	var ids []string
	for _, action := range plan.Actions {
		a, ok := action.(chartengine.UpdateChartAction)
		if ok && !slices.ContainsFunc(a.Values, func(v chartengine.UpdateDimensionValue) bool { return !v.IsEmpty }) {
			ids = append(ids, a.ChartID)
		}
	}
	return ids
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Fail(t, "created a chart", a.ChartID)
		case chartengine.RemoveChartAction:
			assert.Fail(t, "removed a chart", a.ChartID)
		}
	}
}
