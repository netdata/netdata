// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_WorkerLifecycle(t *testing.T) {
	full := readFile(t, "testdata/stats.json")
	conn := &mockConn{data: full}
	c := newTestCollector(t, conn)
	engine := collecttest.NewChartEngine(t, c)
	first := collecttest.CollectPlan(t, c, engine)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	workers := make(map[string][]string)
	for _, action := range first.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			if id := create.Labels["worker_id"]; id != "" {
				workers[id] = append(workers[id], create.ChartID)
			}
		}
	}
	require.NotEmpty(t, workers["1"])
	require.NotEmpty(t, workers["2"])

	conn.data = nil
	collectFailure(t, c, t.Context())
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("workers_requests", nil)
	require.True(t, ok)
	assert.Equal(t, float64(2), value)

	// One failed poll must not retire worker 2. A successful poll without worker 1 retires it immediately.
	conn.data = []byte(`{"workers":[{"id":2,"status":"busy"}]}`)
	var removed, updated []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		switch a := action.(type) {
		case chartengine.RemoveChartAction:
			removed = append(removed, a.ChartID)
		case chartengine.CreateChartAction:
			t.Errorf("unexpected new chart %s", a.ChartID)
		case chartengine.UpdateChartAction:
			updated = append(updated, a.ChartID)
		}
	}
	assert.ElementsMatch(t, workers["1"], removed)
	assert.Subset(t, updated, workers["2"])

	conn.data = readFile(t, "testdata/stats_no_workers.json")
	removed = nil
	for range 12 { // Outlast the metric store's retention window.
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			if a, ok := action.(chartengine.RemoveChartAction); ok {
				removed = append(removed, a.ChartID)
			}
		}
	}
	assert.ElementsMatch(t, workers["2"], removed)

	conn.data = full
	var recreated []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			recreated = append(recreated, a.ChartID)
		}
	}
	assert.ElementsMatch(t, append(workers["1"], workers["2"]...), recreated)
}
