// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"errors"
	"math"
	"os"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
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

func TestCollector_MissingReadings(t *testing.T) {
	client := &mockClient{}
	client.track.RefTime = time.Now()
	cmd := &mockChronyc{output: serverStatsOutput}
	c := newTestCollector(t, client, cmd)
	require.NoError(t, c.Check(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	// A restart and a failed activity query on the first poll leave only tracking data.
	client.track.RefTime = time.Unix(0, 0)
	client.track.Stratum = 3
	client.activityErr = errors.New("timeout")
	for i := range 20 { // longer than chart expiry and metric retention
		plan := collectPlan(t, c, engine)
		if i > 0 {
			assertOnlyUpdates(t, plan)
		}
		reader := c.store.Read(metrix.ReadFlatten())
		assert.Equal(t, 3.0, readField(t, reader, "tracking", "stratum"))
		assertMissing(t, c, "activity")
		assertMissing(t, c, "packets")
		assert.True(t, math.IsNaN(readField(t, reader, "tracking", "ref_measurement_time")))
		assert.Equal(t, 1, cmd.calls)
	}

	client.track.RefTime = time.Now()
	client.activityErr = nil
	plan := collectPlan(t, c, engine)
	assertOnlyUpdates(t, plan)
	reader := c.store.Read(metrix.ReadFlatten())
	assert.False(t, math.IsNaN(readField(t, reader, "tracking", "ref_measurement_time")))
	assert.Zero(t, readField(t, reader, "activity", "online"))
	assert.Equal(t, 45.0, readField(t, reader, "packets", "ntp_received"))
	assert.Equal(t, 2, cmd.calls)
}

func TestCollector_ServerStatsLostAfterCheck(t *testing.T) {
	cmd := &mockChronyc{output: serverStatsOutput}
	c := newTestCollector(t, &mockClient{}, cmd)
	require.NoError(t, c.Check(t.Context()))

	cmd.err = errors.New("chronyc failed")
	for range 2 {
		require.NoError(t, collectCycle(t.Context(), c))
		assertMissing(t, c, "packets")
	}
	assert.Equal(t, 2, cmd.calls)
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), c))
	attempt, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())

	// Each unavailable reading must reach the Agent as an empty dimension, including on the first poll.
	var missing, empty int
	c.store.Read(metrix.ReadFlatten()).ForEachSeries(func(_ string, _ metrix.LabelView, value float64) {
		if math.IsNaN(value) {
			missing++
		}
	})
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				if value.IsEmpty {
					empty++
				}
			}
		}
	}
	assert.Equal(t, missing, empty)
	return plan
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	require.NotEmpty(t, plan.Actions)
	for _, action := range plan.Actions {
		require.IsType(t, chartengine.UpdateChartAction{}, action)
	}
}

func assertMissing(t *testing.T, c *Collector, name string) {
	t.Helper()
	point, ok := c.store.Read().MeasureSet(name, nil)
	require.True(t, ok)
	for _, v := range point.Values {
		assert.True(t, math.IsNaN(v), "%s should have a gap", name)
	}
}
