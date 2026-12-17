// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartTemplate(t *testing.T) {
	tmpl := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, tmpl)
	spec, err := charttpl.DecodeYAML([]byte(tmpl))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), tmpl, nil)
}

func TestCollector_DiskChartIdentity(t *testing.T) {
	c := New()
	c.conn = &mockHddTempConn{
		message: "|/dev/sda|First|30|C||/dev/sensor_status_sda|Second|40|C|",
	}
	plan := collectPlan(t, c, newEngine(t, c))

	// Chart coverage alone cannot detect an ID collision between the two disks.
	got := make(map[string][]map[string]string)
	for _, a := range plan.Actions {
		if ch, ok := a.(chartengine.CreateChartAction); ok {
			got[ch.Meta.Context] = append(got[ch.Meta.Context], ch.Labels)
		}
	}
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	for ctx := range charts {
		assert.ElementsMatch(t, []map[string]string{
			{"disk_id": "sda", "model": "First"},
			{"disk_id": "sensor_status_sda", "model": "Second"},
		}, got[ctx], ctx)
	}
}

func TestCollector_DetectionGapsAndRecovery(t *testing.T) {
	conn := &mockHddTempConn{
		message: "|/dev/a|A|30|C||/dev/b|B|SLP|*||/dev/c|C|20|C|",
	}
	c := New()
	c.conn = conn
	require.NoError(t, c.Check(t.Context()))
	engine := newEngine(t, c)

	// Disk a sleeps, b first reports a temperature, and c disappears before the first poll.
	conn.message = "|/dev/a|Changed|SLP|*||/dev/b|Awake|0|C|"
	first := collectPlan(t, c, engine)
	labels := make(map[string]map[string]string)
	for _, action := range first.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			labels[create.ChartID] = create.Labels
		}
	}

	gaps := map[string]chartReading{
		"a": {statusModel: "A", temperatureModel: "A", status: "slp"},
		"b": {statusModel: "B", temperatureModel: "Awake", status: "ok", celsius: new(int64(0))},
		"c": {statusModel: "C", temperatureModel: "C"},
	}
	assert.Equal(t, gaps, chartReadings(t, first, labels))

	next := func() map[string]chartReading {
		t.Helper()
		plan := collectPlan(t, c, engine)
		for _, action := range plan.Actions {
			require.IsType(t, chartengine.UpdateChartAction{}, action)
		}
		return chartReadings(t, plan, labels)
	}

	// Keep using one planner past both the default chart expiry and the store's series retention.
	for range 20 {
		assert.Equal(t, gaps, next())
	}
	conn.message = "|/dev/a|A|41|C||/dev/b|B|42|C||/dev/c|C|43|C|"
	assert.Equal(t, map[string]chartReading{
		"a": {statusModel: "A", temperatureModel: "A", status: "ok", celsius: new(int64(41))},
		"b": {statusModel: "B", temperatureModel: "Awake", status: "ok", celsius: new(int64(42))},
		"c": {statusModel: "C", temperatureModel: "C", status: "ok", celsius: new(int64(43))},
	}, next())
}

// A chart that receives a gap still contributes its model. A missing update does not.
type chartReading struct {
	statusModel      string
	temperatureModel string
	status           string
	celsius          *int64
}

func chartReadings(t *testing.T, plan chartengine.Plan, labels map[string]map[string]string) map[string]chartReading {
	t.Helper()
	got := make(map[string]chartReading)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		label := labels[update.ChartID]
		id := label["disk_id"]
		reading := got[id]
		require.NotEmpty(t, update.Values)
		if v := update.Values[0]; v.Name == "temperature" {
			reading.temperatureModel = label["model"]
			if !v.IsEmpty {
				reading.celsius = new(v.Int64)
			}
		} else {
			reading.statusModel = label["model"]
			reading.status = activeState(t, update)
		}
		got[id] = reading
	}
	return got
}

func activeState(t *testing.T, update chartengine.UpdateChartAction) string {
	t.Helper()
	var active string
	missing := update.Values[0].IsEmpty
	for _, v := range update.Values {
		require.Equal(t, missing, v.IsEmpty, "partial status on %s", update.ChartID)
		if !v.IsEmpty && v.Int64 != 0 {
			require.Equal(t, int64(1), v.Int64)
			require.Empty(t, active, "multiple active states on %s", update.ChartID)
			active = v.Name
		}
	}
	if !missing {
		require.NotEmpty(t, active, "no active state on %s", update.ChartID)
	}
	return active
}

func newEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	require.NoError(t, collectCycle(t.Context(), c))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}
