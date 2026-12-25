// SPDX-License-Identifier: GPL-3.0-or-later

package logstash

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, nil)
	// The existing form retries detection every minute. File jobs default to no retry.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["logstash"], New().Config, "autodetection_retry")
}

func TestCollector_PipelineLifecycle(t *testing.T) {
	// main and main_backup exercise prefix removal. duration_main can collide
	// with main if one chart's base ID extends the other with "_duration".
	const all = `{"pipelines":{
		"main":{"events":{"in":11}},
		"main_backup":{"events":{"in":20}},
		"duration_main":{"events":{"in":19}}
	}}`
	const remaining = `{"pipelines":{"main_backup":{"events":{"in":21}}}}`
	// Keep the other pipelines absent past store retention before they return.
	bodies := []string{all, "bad response"}
	const absentPolls = 12
	for range absentPolls {
		bodies = append(bodies, remaining)
	}
	c := newTestCollector(t, replies(t, append(bodies, all)...))
	engine := collecttest.NewChartEngine(t, c)
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	var pipelineContexts []string
	for ctx, chart := range charts {
		if chart.Instances != nil && slices.Contains(chart.Instances.ByLabels, "pipeline") {
			pipelineContexts = append(pipelineContexts, ctx)
		}
	}
	require.NotEmpty(t, pipelineContexts)

	first := collecttest.CollectPlan(t, c, engine)
	byPipeline := make(map[string][]string)
	var retiring []string
	for _, action := range first.Actions {
		created, ok := action.(chartengine.CreateChartAction)
		if !ok {
			continue
		}
		if id, ok := created.Labels["pipeline"]; ok {
			byPipeline[id] = append(byPipeline[id], created.Meta.Context)
			if id != "main_backup" {
				retiring = append(retiring, created.ChartID)
			}
		}
	}
	for _, id := range []string{"main", "main_backup", "duration_main"} {
		assert.ElementsMatch(t, pipelineContexts, byPipeline[id], id)
	}

	seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Equal(t, seq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	var removed []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.RemoveChartAction); ok {
			removed = append(removed, a.ChartID)
		}
	}
	assert.ElementsMatch(t, retiring, removed)

	for range absentPolls - 1 {
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			assert.NotEqual(t, chartengine.ActionCreateChart, action.Kind())
			assert.NotEqual(t, chartengine.ActionRemoveChart, action.Kind())
		}
	}

	var recreated []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			recreated = append(recreated, a.ChartID)
		}
	}
	assert.ElementsMatch(t, retiring, recreated)
}
