// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"bytes"
	"maps"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The chart engine is the reference: names share charts exactly when it gives them the same chart IDs.
func TestFunctionChartKey(t *testing.T) {
	for name, tc := range map[string]struct {
		names  [2]string
		shared bool
	}{
		"dot":                 {names: [2]string{"a.b", "a_b"}, shared: true},
		"backslash":           {names: [2]string{`a\b`, "a_b"}, shared: true},
		"single quote":        {names: [2]string{"a'b", "ab"}, shared: true},
		"space":               {names: [2]string{"a b", "a_b"}, shared: true},
		"repeated space":      {names: [2]string{"a  b", "a b"}, shared: true},
		"leading space":       {names: [2]string{" a", "a"}, shared: true},
		"trailing space":      {names: [2]string{"a ", "a"}, shared: true},
		"only spaces":         {names: [2]string{"  ", "_"}, shared: true},
		"slash":               {names: [2]string{"a/b", "a_b"}},
		"dash":                {names: [2]string{"a-b", "a_b"}},
		"repeated underscore": {names: [2]string{"a__b", "a_b"}},
		"case":                {names: [2]string{"A", "a"}},
		"prefix":              {names: [2]string{"a", "a_more"}},
	} {
		t.Run(name, func(t *testing.T) {
			var ids [2][]string
			for i, name := range tc.names {
				c, _ := testCollector(t, map[string]string{
					"status":         reply(name + "\t4\t3\t1"),
					"prioritystatus": reply(name + "\t0\t1\t2\t1"),
				})
				for _, chart := range createdCharts(collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))) {
					ids[i] = append(ids[i], chart.ChartID)
				}
			}

			keysMatch := functionChartKey(tc.names[0]) == functionChartKey(tc.names[1])
			assert.Equal(t, tc.shared, keysMatch)
			if tc.shared {
				assert.ElementsMatch(t, ids[0], ids[1])
			} else {
				assert.NotSubset(t, ids[0], ids[1])
			}
		})
	}
}

func TestCollector_FunctionsWithSameChartID(t *testing.T) {
	first := map[string]string{
		"status":         "app.one\t4\t3\t1",
		"prioritystatus": "app.one\t0\t1\t2\t1",
	}
	second := map[string]string{
		"status":         "app_one\t10\t5\t2",
		"prioritystatus": "app_one\t4\t2\t3\t2",
	}
	c, srv := testCollector(t, map[string]string{
		"status":         reply(first["status"], second["status"]),
		"prioritystatus": reply(second["prioritystatus"], first["prioritystatus"]),
	})
	engine := collecttest.NewChartEngine(t, c)

	want := map[string]map[string]float64{
		"": {
			"jobs_running": 8, "jobs_waiting": 6,
			"priority_high": 4, "priority_normal": 3, "priority_low": 5,
		},
		"app.one": {
			"function_jobs_running": 3, "function_jobs_waiting": 1, "function_workers_available": 1,
			"function_priority_high": 0, "function_priority_normal": 1, "function_priority_low": 2,
		},
	}
	created := createdCharts(collecttest.CollectPlan(t, c, engine))
	assert.Equal(t, want, samples(c))

	// Gearman does not keep the order of its functions.
	srv.replies["status"] = reply(second["status"], first["status"])
	srv.replies["prioritystatus"] = reply(first["prioritystatus"], second["prioritystatus"])
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, want, samples(c))

	// The other function takes over the same charts as soon as the first one is gone.
	srv.replies["status"] = reply(second["status"])
	srv.replies["prioritystatus"] = reply(second["prioritystatus"])
	plan := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, map[string]map[string]float64{
		"": {
			"jobs_running": 5, "jobs_waiting": 5,
			"priority_high": 4, "priority_normal": 2, "priority_low": 3,
		},
		"app_one": {
			"function_jobs_running": 5, "function_jobs_waiting": 5, "function_workers_available": 2,
			"function_priority_high": 4, "function_priority_normal": 2, "function_priority_low": 3,
		},
	}, samples(c))
	assert.Empty(t, createdCharts(plan))

	var relabeled []string
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.RemoveChartAction:
			assert.Fail(t, "chart removed", action.ChartID)
		case chartengine.UpdateChartLabelsAction:
			assert.Equal(t, "app_one", action.Labels["function_name"])
			relabeled = append(relabeled, action.ChartID)
		}
	}
	for _, chart := range created {
		if chart.Labels["function_name"] != "" {
			assert.Contains(t, relabeled, chart.ChartID)
		}
	}
}

func TestCollector_FunctionsWithoutCharts(t *testing.T) {
	status := func(names ...string) string {
		var rows []string
		for _, name := range names {
			rows = append(rows, name+"\t4\t3\t1")
		}
		return reply(rows...)
	}
	c, srv := testCollector(t, map[string]string{
		"status":         status("a.b", "a_b", `a\b`, "c.d", "c_d"),
		"prioritystatus": reply(),
	})
	var log bytes.Buffer
	c.Logger = logger.NewWithWriter(&log)

	require.NoError(t, collectCycle(t.Context(), c))
	assert.ElementsMatch(t, []string{"", "a.b", "c.d"}, slices.Collect(maps.Keys(samples(c))))

	// Another function without charts is gone, and the rest is in another order.
	srv.replies["status"] = status(`a\b`, "a.b", "c_d", "c.d")
	require.NoError(t, collectCycle(t.Context(), c))
	assert.ElementsMatch(t, []string{"", "a.b", "c.d"}, slices.Collect(maps.Keys(samples(c))))

	assert.Equal(t, 1, bytes.Count(log.Bytes(), []byte("functions without charts")))
	assert.Contains(t, log.String(), "chart IDs are taken: 3,")
}

func TestCollector_FunctionInOneReply(t *testing.T) {
	c, srv := testCollector(t, map[string]string{
		"status":         reply("resize\t4\t3\t1"),
		"prioritystatus": reply("send\t1\t2\t3\t1"),
	})
	want := map[string]map[string]float64{
		"": {
			"jobs_running": 3, "jobs_waiting": 1,
			"priority_high": 1, "priority_normal": 2, "priority_low": 3,
		},
		"resize": {
			"function_jobs_running": 3, "function_jobs_waiting": 1, "function_workers_available": 1,
		},
		"send": {
			"function_priority_high": 1, "function_priority_normal": 2, "function_priority_low": 3,
		},
	}
	assert.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, want, samples(c))

	// A function that Gearman lists no more is forgotten.
	srv.replies["status"], srv.replies["prioritystatus"] = reply(), reply()
	assert.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, map[string]map[string]float64{
		"": {
			"jobs_running": 0, "jobs_waiting": 0,
			"priority_high": 0, "priority_normal": 0, "priority_low": 0,
		},
	}, samples(c))
	assert.Empty(t, c.functions)
	assert.Empty(t, c.chartOwners)
}

func createdCharts(plan chartengine.Plan) []chartengine.CreateChartAction {
	var charts []chartengine.CreateChartAction
	for _, action := range plan.Actions {
		if chart, ok := action.(chartengine.CreateChartAction); ok {
			charts = append(charts, chart)
		}
	}
	return charts
}
