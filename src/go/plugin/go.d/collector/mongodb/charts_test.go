// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import (
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	e, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, e.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return e
}

func collectPlan(t *testing.T, c *Collector, e *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), c))
	a, err := e.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := a.Plan()
	require.NoError(t, a.Commit())
	return plan
}

// Multiple lock and commit variants share a context. Compare each rendered
// instance against the single documented row, including its scope labels.
func TestMetadataDocumentsCharts(t *testing.T) {
	raw, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(raw, "")
	require.NoError(t, err)
	var doc struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Name   string
					Labels []struct{ Name string }
				}
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	labels := map[string][]string{}
	for _, scope := range doc.Modules[0].Metrics.Scopes {
		for _, l := range scope.Labels {
			labels[scope.Name] = append(labels[scope.Name], l.Name)
		}
	}
	rows := map[string]collecttest.MetadataMetric{}
	for _, row := range module.Metrics {
		require.NotContains(t, rows, row.Name)
		rows[row.Name] = row
	}
	seen := map[string]bool{}
	for _, m := range []*mockMongoClient{caseMongodReplicaSet(), caseMongos()} {
		c := newTestCollector(t, m)
		plan := collectPlan(t, c, newEngine(t, c))
		dimensions := map[string][]string{}
		for _, action := range plan.Actions {
			if d, ok := action.(chartengine.CreateDimensionAction); ok {
				dimensions[d.ChartID] = append(dimensions[d.ChartID], d.Name)
			}
		}
		for _, action := range plan.Actions {
			chart, ok := action.(chartengine.CreateChartAction)
			if !ok {
				continue
			}
			meta := chart.Meta
			row, ok := rows[meta.Context]
			require.True(t, ok, "undocumented context %s", meta.Context)
			seen[meta.Context] = true
			assert.ElementsMatch(t, labels[row.Scope], slices.Collect(maps.Keys(chart.Labels)), chart.ChartID)
			assert.Equal(t, row.Unit, meta.Units, chart.ChartID)
			assert.Equal(t, row.ChartType, string(meta.Type), chart.ChartID)
			assert.Equal(t, row.Dimensions, dimensions[chart.ChartID], chart.ChartID)
			if chart.Labels["lock_type"] != "" {
				// Each lock title prefixes the shared description with the type of lock.
				assert.True(
					t,
					strings.HasSuffix(strings.ToLower(meta.Title), " "+strings.ToLower(row.Description)),
					chart.ChartID,
				)
			} else {
				assert.Equal(t, row.Description, meta.Title, chart.ChartID)
			}
		}
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(rows)), slices.Collect(maps.Keys(seen)))
}

func TestCollector_ChartLifecycle(t *testing.T) {
	for name, tc := range map[string]struct {
		client       *mockMongoClient
		label, value string
		fail         func(*mockMongoClient, bool)
		remove       func(*mockMongoClient, bool)
	}{
		"database with a shared name prefix": {
			client: &mockMongoClient{names: []string{"db", "db_archive"}},
			label:  "database", value: "db",
			fail: func(m *mockMongoClient, v bool) { m.errOnListDatabaseNames = v },
			remove: func(m *mockMongoClient, v bool) {
				m.names = []string{"db_archive"}
				if !v {
					m.names = append(m.names, "db")
				}
			},
		},
		"replica members": {
			client: caseMongodReplicaSet(), label: "repl_set_member",
			fail:   func(m *mockMongoClient, v bool) { m.errOnReplSetGetStatus = v },
			remove: func(m *mockMongoClient, v bool) { m.noMembers = v },
		},
		"shards": {
			client: caseMongos(), label: "shard_id",
			fail:   func(m *mockMongoClient, v bool) { m.errOnShardChunks = v },
			remove: func(m *mockMongoClient, v bool) { m.noShards = v },
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.client)
			require.NoError(t, c.Check(t.Context()))
			e := newEngine(t, c)
			ids := map[string]bool{}
			for _, action := range collectPlan(t, c, e).Actions {
				if a, ok := action.(chartengine.CreateChartAction); ok && a.Labels[tc.label] != "" &&
					(tc.value == "" || tc.value == a.Labels[tc.label]) {
					ids[a.ChartID] = true
				}
			}
			require.NotEmpty(t, ids)
			tc.fail(tc.client, true)
			// Remain absent beyond both store retention and default chart expiry.
			for range 12 {
				updated := map[string]bool{}
				for _, action := range collectPlan(t, c, e).Actions {
					switch a := action.(type) {
					case chartengine.RemoveChartAction, chartengine.CreateChartAction:
						t.Fatalf("unexpected chart change on partial response: %v", a)
					case chartengine.UpdateChartAction:
						if ids[a.ChartID] {
							updated[a.ChartID] = true
							require.NotEmpty(t, a.Values)
							for _, v := range a.Values {
								require.True(t, v.IsEmpty, "%s: %v", a.ChartID, v)
							}
						}
					}
				}
				require.Equal(t, ids, updated)
			}
			tc.fail(tc.client, false)
			tc.remove(tc.client, true)
			removed := map[string]bool{}
			for _, action := range collectPlan(t, c, e).Actions {
				if a, ok := action.(chartengine.RemoveChartAction); ok {
					removed[a.ChartID] = true
				}
			}
			assert.Equal(t, ids, removed)
			tc.remove(tc.client, false)
			returned := map[string]bool{}
			for _, action := range collectPlan(t, c, e).Actions {
				if a, ok := action.(chartengine.CreateChartAction); ok {
					returned[a.ChartID] = true
				}
			}
			assert.Equal(t, ids, returned)
		})
	}
}

func TestCollector_ReplicaFailover(t *testing.T) {
	const (
		originalSelf = "mongodb-primary:27017"
		originalPeer = "mongodb-secondary:27017"
	)
	m := caseMongodReplicaSet()
	c := newTestCollector(t, m)
	require.NoError(t, c.Check(t.Context()))
	e := newEngine(t, c)
	collectPlan(t, c, e)
	require.Positive(t, measurements(c, "repl_set_member", originalPeer)["peer_uptime"])

	// Follow a new primary. The same names now appear in the opposite order.
	m.changeMembers = func(members []documentReplSetMember) {
		members[0].Name, members[1].Name = members[1].Name, members[0].Name
	}
	for _, action := range collectPlan(t, c, e).Actions {
		switch a := action.(type) {
		case chartengine.RemoveChartAction:
			t.Errorf("removed %s during failover", a.ChartID)
		case chartengine.CreateChartAction:
			t.Errorf("created %s during failover", a.ChartID)
		}
	}
	self := measurements(c, "repl_set_member", originalPeer)
	peer := measurements(c, "repl_set_member", originalSelf)
	assert.Equal(t, float64(1), self["member_primary"])
	assert.Equal(t, float64(1), peer["member_secondary"])
	for _, key := range []string{"peer_uptime", "peer_ping_rtt", "peer_heartbeat_latency"} {
		assert.True(t, math.IsNaN(self[key]), key)
		assert.NotContains(t, peer, key)
	}

	// A fresh membership uses the new roles to select peer charts.
	m.noMembers = true
	collectPlan(t, c, e)
	m.noMembers = false
	collectPlan(t, c, e)
	assert.Positive(t, measurements(c, "repl_set_member", originalSelf)["peer_uptime"])
	assert.NotContains(t, measurements(c, "repl_set_member", originalPeer), "peer_uptime")
}

func TestCollector_ChartTemplate(t *testing.T) {
	tpl := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, tpl)
	spec, err := charttpl.DecodeYAML([]byte(tpl))
	require.NoError(t, err)
	require.NoError(t, spec.Validate())
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)
}
