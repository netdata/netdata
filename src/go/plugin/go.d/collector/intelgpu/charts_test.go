// SPDX-License-Identifier: GPL-3.0-or-later

package intelgpu

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ChartTemplate(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func TestCollector_EngineLifecycle(t *testing.T) {
	collr := New()
	mock := &mockIntelGpuTop{
		gpuSummaryJson: []byte(`{"engines":{"Video/0":{"busy":42}}}`),
	}
	collr.exec = mock
	require.NoError(t, collr.Check(t.Context()))
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(collr.ChartTemplateYAML()), 1))

	// The engine seen at detection is missing from the first scheduled sample.
	mock.gpuSummaryJson = []byte(`{"engines":{"Video/1":{"busy":0},"Compute/0":{"busy":7},"Other/0":{"busy":2}}}`)
	first := collectPlan(t, collr, engine)
	ids := make(map[string]string)
	var labels []map[string]string
	for _, action := range first.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok && len(a.Labels) > 0 {
			ids[a.Labels["engine_instance"]] = a.ChartID
			labels = append(labels, a.Labels)
		}
	}
	require.ElementsMatch(t, []map[string]string{
		{"engine_instance": "Video/0", "engine_class": "Video"},
		{"engine_instance": "Video/1", "engine_class": "Video"},
		{"engine_instance": "Compute/0", "engine_class": "Compute"},
		{"engine_instance": "Other/0", "engine_class": "unknown"},
	}, labels)
	assert.True(t, engineReading(t, first, ids["Video/0"]).IsEmpty)
	idle := engineReading(t, first, ids["Video/1"])
	assert.False(t, idle.IsEmpty)
	assert.Zero(t, idle.Int64)

	// A gap longer than the default chart and series expiry must not retire the engine.
	for range 12 {
		plan := collectPlan(t, collr, engine)
		assert.True(t, engineReading(t, plan, ids["Video/0"]).IsEmpty)
	}
	mock.gpuSummaryJson = []byte(`{"engines":{"Video/0":{"busy":8.125}}}`)
	recovered := collectPlan(t, collr, engine)
	reading := engineReading(t, recovered, ids["Video/0"])
	assert.False(t, reading.IsEmpty)
	assert.Equal(t, int64(812), reading.Int64)
	assert.True(t, engineReading(t, recovered, ids["Video/1"]).IsEmpty)
}

func collectPlan(t *testing.T, collr *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), collr))
	attempt, err := engine.PreparePlan(collr.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

func engineReading(t *testing.T, plan chartengine.Plan, id string) chartengine.UpdateDimensionValue {
	t.Helper()
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.UpdateChartAction); ok && a.ChartID == id {
			require.NotEmpty(t, a.Values)
			return a.Values[0]
		}
	}
	t.Fatalf("no update for engine chart %s", id)
	return chartengine.UpdateDimensionValue{}
}
