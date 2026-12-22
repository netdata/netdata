// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"maps"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	c := New()
	template := c.ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/gearman.conf")

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
	collecttest.AssertConfigSchemaMatchesMetadata(t, "config_schema.json", "metadata.yaml")
}

func TestCollector_FunctionLifecycle(t *testing.T) {
	c, conn := testCollector(t)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan {
		t.Helper()
		return collecttest.CollectPlan(t, c, engine)
	}

	// Learn the charts supplied by each command independently. A function present
	// only at detection must not leak into the first scheduled poll.
	const status = "main 3 2 4\n"
	const priority = "main 1 2 0 4\n"
	const otherStatus = "main_more 5 1 6\n.\n"
	const otherPriority = "main_more 1 2 2 6\n.\n"
	conn.status = []byte(status + otherStatus)
	conn.priority = []byte(otherPriority)
	first := createdFunctions(poll())
	require.ElementsMatch(t, []string{"main", "main_more"}, slices.Collect(maps.Keys(first)))
	statusIDs := first["main"]
	conn.priority = []byte(priority + otherPriority)
	priorityIDs := createdFunctions(poll())["main"]
	require.NotEmpty(t, priorityIDs)

	// Dropping status must leave priority and the longer name alone.
	conn.status = []byte(otherStatus)
	assert.ElementsMatch(t, statusIDs, removedCharts(poll()))
	assert.Equal(t, map[string]float64{
		"function_priority_high": 1, "function_priority_normal": 2, "function_priority_low": 0,
	}, samples(c)["main"])
	conn.priority = []byte(otherPriority)
	assert.ElementsMatch(t, priorityIDs, removedCharts(poll()))
	for range 12 {
		plan := poll()
		assert.Empty(t, removedCharts(plan))
		assert.Empty(t, createdFunctions(plan))
	}
	assert.NotContains(t, samples(c, metrix.ReadRaw()), "main")
	conn.status = []byte(status + otherStatus)
	conn.priority = []byte(priority + otherPriority)
	recovered := createdFunctions(poll())
	assert.ElementsMatch(t, append(statusIDs, priorityIDs...), recovered["main"])
	assert.NotContains(t, recovered, "main_more")
}

func TestCollector_FunctionChartCollision(t *testing.T) {
	for name, tc := range map[string]struct {
		first, other, label string
	}{
		"dot":            {first: "a.b", other: "a_b", label: "a.b"},
		"backslash":      {first: `a\b`, other: "a_b", label: `a\b`},
		"single quote":   {first: "a'_b", other: "a_b", label: "a'_b"},
		"space":          {first: "a b", other: "a_b", label: "a_b"},
		"repeated space": {first: "a  b", other: "a b", label: "a_b"},
		"leading space":  {first: " a_b", other: "a_b", label: "a_b"},
		"trailing space": {first: "a_b ", other: "a_b", label: "a_b"},
	} {
		t.Run(name, func(t *testing.T) {
			c, conn := testCollector(t)
			engine := collecttest.NewChartEngine(t, c)
			status := tc.first + "\t4\t3\t1\n"
			priority := tc.first + "\t0\t1\t2\t1\n"
			otherStatus := tc.other + "\t10\t5\t2\n"
			otherPriority := tc.other + "\t0\t2\t3\t2\n"

			// The commands can return the same functions in different orders.
			conn.status = []byte(status + otherStatus + ".\n")
			conn.priority = []byte(otherPriority + priority + ".\n")
			require.NoError(t, c.Check(t.Context()))

			conn.status = []byte(otherStatus + status + ".\n")
			conn.priority = []byte(priority + otherPriority + ".\n")
			created := createdFunctions(collecttest.CollectPlan(t, c, engine))
			label := tc.label
			require.ElementsMatch(t, []string{label}, slices.Collect(maps.Keys(created)))
			assert.Equal(t, map[string]map[string]float64{
				"": {
					"jobs_running": 8, "jobs_waiting": 6,
					"priority_high": 0, "priority_normal": 3, "priority_low": 5,
				},
				label: {
					"function_jobs_running": 3, "function_jobs_waiting": 1, "function_workers_available": 1,
					"function_priority_high": 0, "function_priority_normal": 1, "function_priority_low": 2,
				},
			}, samples(c))

			// A surviving function takes over the same IDs in this poll.
			conn.status = []byte(otherStatus + ".\n")
			conn.priority = []byte(otherPriority + ".\n")
			plan := collecttest.CollectPlan(t, c, engine)
			assert.Empty(t, removedCharts(plan))
			assert.Equal(t, map[string]float64{
				"function_jobs_running": 5, "function_jobs_waiting": 5, "function_workers_available": 2,
				"function_priority_high": 0, "function_priority_normal": 2, "function_priority_low": 3,
			}, samples(c)["a_b"])
			if label != "a_b" {
				var relabeled []string
				for _, action := range plan.Actions {
					if a, ok := action.(chartengine.UpdateChartLabelsAction); ok && a.Labels["function_name"] == "a_b" {
						relabeled = append(relabeled, a.ChartID)
					}
				}
				assert.ElementsMatch(t, created[label], relabeled)
			}
		})
	}
}

func createdFunctions(plan chartengine.Plan) map[string][]string {
	ids := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			if name, ok := a.Labels["function_name"]; ok {
				ids[name] = append(ids[name], a.ChartID)
			}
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
