// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestChartTemplate(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func TestCollector_ChartLifecycle(t *testing.T) {
	client := fixtureClient()
	first := client.peers[1]
	addr := first["srcadr"]
	other := "203.0.113.10"
	client.ids = []uint16{1, 2}
	client.peers[2] = map[string]string{"srcadr": other, "offset": "0.123"}
	now := time.Now()
	c := newTestCollector(t, client, true)
	c.now = func() time.Time { return now }
	require.NoError(t, c.Check(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	plan := func() chartengine.Plan {
		t.Helper()
		require.NoError(t, collectCycle(t, c, t.Context()))
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		result := attempt.Plan()
		require.NoError(t, attempt.Commit())
		return result
	}

	// Discovery succeeded in Check, but the first scheduled read fails.
	delete(client.peers, 1)
	initial := plan()
	created := chartsByPeer(t, initial)
	require.NotEmpty(t, created[addr])
	require.NotEmpty(t, created[other])
	assertPeerGaps(t, initial, created[addr])

	client.peers[1] = first
	recovered := plan()
	assert.Empty(t, chartsByPeer(t, recovered))
	assert.Equal(t, float64(312000), samples(c)[addr]["peer_offset"])

	// Poll failures outlasting store retention must not retire an association.
	delete(client.peers, 1)
	for range 12 {
		assertPeerGaps(t, plan(), created[addr])
	}
	assert.Equal(t, 1, client.lists)

	// A failed list leaves the inventory intact, with polling suspended until the next refresh.
	now = now.Add(3*time.Minute + time.Second)
	client.listErr = true
	client.queries = nil
	failed := plan()
	assertPeerGaps(t, failed, created[addr])
	assertPeerGaps(t, failed, created[other])
	client.listErr = false
	now = now.Add(time.Minute)
	assertPeerGaps(t, plan(), created[other])
	assert.Empty(t, client.queries)
	assert.Equal(t, 2, client.lists)

	// Only the address absent from the refreshed inventory is retired.
	client.ids = []uint16{2}
	now = now.Add(3 * time.Minute)
	assert.ElementsMatch(t, created[addr], removedCharts(plan()))
	assert.Equal(t, float64(123000), samples(c)[other]["peer_offset"])

	client.ids = []uint16{1, 2}
	client.peers[1] = first
	now = now.Add(3*time.Minute + time.Second)
	returned := chartsByPeer(t, plan())
	assert.ElementsMatch(t, created[addr], returned[addr])
	assert.Empty(t, returned[other])

	client.ids = nil
	now = now.Add(3*time.Minute + time.Second)
	assert.ElementsMatch(t, append(created[addr], created[other]...), removedCharts(plan()))
}

// Compare the instances observed on the first plan with subsequent plans, regardless of chart IDs.
func chartsByPeer(t *testing.T, plan chartengine.Plan) map[string][]string {
	t.Helper()
	charts := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			if addr, ok := a.Labels["peer_address"]; ok {
				assert.Equal(t, map[string]string{"peer_address": addr}, a.Labels)
				charts[addr] = append(charts[addr], a.ChartID)
			} else {
				assert.Empty(t, a.Labels)
			}
		}
	}
	return charts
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

func assertPeerGaps(t *testing.T, plan chartengine.Plan, ids []string) {
	t.Helper()
	assert.Empty(t, removedCharts(plan))
	updates := make(map[string][]chartengine.UpdateDimensionValue)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok {
			updates[a.ChartID] = a.Values
		}
	}
	for _, id := range ids {
		require.NotEmpty(t, updates[id], id)
		for _, v := range updates[id] {
			assert.True(t, v.IsEmpty, id)
		}
	}
}
