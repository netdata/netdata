// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	alerts := readFile(t, "../../../../../health/health.d/beanstalkd.conf")
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, alerts, chartTemplateYAML)
	collecttest.AssertHealthAlertsMatchMetadataWith(t, alerts, metadata, collecttest.HealthAlertsCheck{
		ChartTemplate: chartTemplateYAML,
	})
}

func TestCollector_TubeLifecycle(t *testing.T) {
	c, srv := testCollector(t, "!skip *")
	now := time.Now()
	c.now = func() time.Time { return now }
	srv.replies["list-tubes"] = response("- skip\n- main\n- main_worker")
	srv.replies["stats-tube main"] = response("name: main\ncurrent-jobs-ready: 6")
	srv.replies["stats-tube main_worker"] = response("name: main_worker\ntotal-jobs: 11")
	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, []string{"stats", "list-tubes", "stats-tube main", "stats-tube main_worker"}, srv.commands)

	engine := collecttest.NewChartEngine(t, c)
	poll := func() chartengine.Plan {
		t.Helper()
		srv.commands = nil
		return collecttest.CollectPlan(t, c, engine)
	}

	// The second tube disappears from the replies after detection. Do not lose its charts
	// or replay its readings, even if the outage outlasts store retention.
	srv.replies["stats-tube main_worker"] = "INTERNAL_ERROR\r\n"
	srv.replies["stats"] = response("current-jobs-buried: 7")
	initial := poll()
	ids := tubeCharts(initial)
	require.NotEmpty(t, ids["main"])
	require.NotEmpty(t, ids["main_worker"])
	assert.Equal(t, []string{"stats", "stats-tube main", "stats-tube main_worker"}, srv.commands)
	assert.Equal(t, float64(7), samples(c)[""]["current_jobs_buried"])
	assert.Equal(t, float64(6), samples(c)["main"]["tube_current_jobs_ready"])
	assertGaps(t, initial, ids["main_worker"])
	for range 12 {
		assertGaps(t, poll(), ids["main_worker"])
	}
	srv.replies["stats-tube main_worker"] = response("name: main_worker\ntotal-jobs: 12")
	assert.Empty(t, tubeCharts(poll()))
	assert.Equal(t, float64(12), samples(c)["main_worker"]["tube_total_jobs"])

	now = now.Add(time.Minute + time.Second)
	srv.replies["list-tubes"] = "INTERNAL_ERROR\r\n"
	failed := poll()
	assert.Equal(t, []string{"stats", "list-tubes"}, srv.commands)
	assertGaps(t, failed, ids["main"])
	assertGaps(t, failed, ids["main_worker"])

	// A complete discovery retires exactly the missing tube, including when its name
	// prefixes a surviving tube. Reappearance restores its original identity.
	srv.replies["list-tubes"] = response("- main_worker")
	assert.ElementsMatch(t, ids["main"], removedCharts(poll()))
	assert.Equal(t, []string{"stats", "list-tubes", "stats-tube main_worker"}, srv.commands)
	now = now.Add(time.Minute + time.Second)
	srv.replies["list-tubes"] = response("- main\n- main_worker")
	assert.Equal(t, map[string][]string{"main": ids["main"]}, tubeCharts(poll()))
}

func TestCollector_MissingTube(t *testing.T) {
	for name, reply := range map[string]string{
		"not found":  "NOT_FOUND\r\n",
		"empty name": response("name: ''"),
	} {
		t.Run(name, func(t *testing.T) {
			c, srv := testCollector(t, "")
			engine := collecttest.NewChartEngine(t, c)
			ids := tubeCharts(collecttest.CollectPlan(t, c, engine))["default"]
			require.NotEmpty(t, ids)
			srv.replies["stats-tube default"] = reply
			assert.ElementsMatch(t, ids, removedCharts(collecttest.CollectPlan(t, c, engine)))
			srv.commands = nil
			collecttest.CollectPlan(t, c, engine)
			assert.Equal(t, []string{"stats"}, srv.commands)
		})
	}
}

func TestCollector_TubeChartCollision(t *testing.T) {
	c, srv := testCollector(t, "*")
	srv.replies["list-tubes"] = response("- app.one\n- app_one")
	srv.replies["stats-tube app.one"] = response(
		"name: app.one\ncurrent-jobs-ready: 5\npause: 3.8\npause-time-left: 1.7",
	)
	srv.replies["stats-tube app_one"] = response("name: app_one\ncurrent-jobs-ready: 8")
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	created := tubeCharts(plan)
	require.NotEmpty(t, created["app.one"])
	assert.NotContains(t, created, "app_one")
	values := samples(c)
	assert.NotContains(t, values, "app_one")
	assert.Equal(t, float64(5), values["app.one"]["tube_current_jobs_ready"])
	assert.Equal(t, float64(3), values["app.one"]["tube_pause"])
	assert.Equal(t, float64(1), values["app.one"]["tube_pause_time_left"])
}

func tubeCharts(plan chartengine.Plan) map[string][]string {
	ids := make(map[string][]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			if name, ok := a.Labels["tube_name"]; ok {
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

func assertGaps(t *testing.T, plan chartengine.Plan, ids []string) {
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
