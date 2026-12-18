// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartLifecycle(t *testing.T) {
	daemon := fixtureNTPD()
	first := daemon.peers[1]
	addr := first["srcadr"]
	other := "203.0.113.10"
	daemon.assocs = []uint16{1, 2}
	daemon.peers[2] = map[string]string{"srcadr": other, "offset": "0.123"}
	now := time.Now()
	c := newTestCollector(t, daemon, true)
	c.now = func() time.Time { return now }
	require.NoError(t, c.Check(t.Context()))

	engine := collecttest.NewChartEngine(t, c)
	plan := func() chartengine.Plan {
		t.Helper()
		return collecttest.CollectPlan(t, c, engine)
	}

	// Discovery succeeded in Check, but the first scheduled read fails.
	delete(daemon.peers, 1)
	initial := plan()
	created := chartsByPeer(initial)
	require.NotEmpty(t, created[addr])
	require.NotEmpty(t, created[other])
	assertPeerGaps(t, initial, created[addr])

	daemon.peers[1] = first
	recovered := plan()
	assert.Empty(t, chartsByPeer(recovered))
	assert.Equal(t, float64(312000), samples(c)[addr]["peer_offset"])

	// Poll failures outlasting store retention must not retire an association.
	delete(daemon.peers, 1)
	for range 12 {
		assertPeerGaps(t, plan(), created[addr])
	}
	assert.Equal(t, 1, daemon.lists)

	// A failed list leaves the inventory intact, with polling suspended until the next refresh.
	now = now.Add(3*time.Minute + time.Second)
	daemon.listErr = true
	daemon.queries = nil
	failed := plan()
	assertPeerGaps(t, failed, created[addr])
	assertPeerGaps(t, failed, created[other])
	daemon.listErr = false
	now = now.Add(time.Minute)
	assertPeerGaps(t, plan(), created[other])
	assert.Empty(t, daemon.queries)
	assert.Equal(t, 2, daemon.lists)

	// Only the address absent from the refreshed inventory is retired.
	daemon.assocs = []uint16{2}
	now = now.Add(3 * time.Minute)
	assert.ElementsMatch(t, created[addr], removedCharts(plan()))
	assert.Equal(t, float64(123000), samples(c)[other]["peer_offset"])

	daemon.assocs = []uint16{1, 2}
	daemon.peers[1] = first
	now = now.Add(3*time.Minute + time.Second)
	returned := chartsByPeer(plan())
	assert.ElementsMatch(t, created[addr], returned[addr])
	assert.Empty(t, returned[other])

	daemon.assocs = nil
	now = now.Add(3*time.Minute + time.Second)
	assert.ElementsMatch(t, append(created[addr], created[other]...), removedCharts(plan()))
}

// chartsByPeer returns the IDs of the peer charts a plan creates, by peer address.
func chartsByPeer(plan chartengine.Plan) map[string][]string {
	charts := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			if addr, ok := a.Labels["peer_address"]; ok {
				charts[addr] = append(charts[addr], a.ChartID)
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
