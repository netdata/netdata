// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The first valid report decides which optional charts a job has.
func TestCollector_OptionalCharts(t *testing.T) {
	const minimalStatus = "BusyWorkers: 0\nIdleWorkers: 1\nScoreboard: _\n"

	tests := map[string]struct {
		status  string
		present []string
		absent  []string
	}{
		"none": {
			status: minimalStatus,
			absent: []string{"connections_total", "async_connections_keepalive", "total_accesses", "uptime_seconds"},
		},
		"asynchronous MPM": {
			status:  minimalStatus + "ConnsTotal: 0\nConnsAsyncKeepAlive: 0\n",
			present: []string{"connections_total", "async_connections_keepalive"},
			absent:  []string{"total_accesses", "average_requests_per_second", "uptime_seconds"},
		},
		"extended status": {
			status:  minimalStatus + "Total Accesses: 0\n",
			present: []string{"total_accesses", "average_requests_per_second", "uptime_seconds"},
			absent:  []string{"connections_total", "async_connections_keepalive"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, setStatus := newTestCollector(t, []byte(test.status))
			require.NoError(t, c.Check(t.Context()))

			setStatus(dataEventExtendedStatus)

			readings := collectReadings(t, c)
			for _, metric := range append(test.present, "workers_idle", "scoreboard_waiting") {
				assert.Contains(t, readings, metric)
			}
			for _, metric := range test.absent {
				assert.NotContains(t, readings, metric)
			}
		})
	}
}

// The names of the readings are dimensions. They must not become chart labels.
func TestCollector_ChartsHaveNoLabels(t *testing.T) {
	c, _ := newTestCollector(t, dataEventExtendedStatus)

	created := 0
	for _, action := range collectPlan(t, c, newTestEngine(t, c)).Actions {
		if chart, ok := action.(chartengine.CreateChartAction); ok {
			created++
			assert.Empty(t, chart.Labels, chart.ChartID)
		}
	}
	assert.NotZero(t, created)
}

// Apache reports the averages in requests and bytes, and the charts can have larger units.
func TestCollector_ChartsShowReportedAverages(t *testing.T) {
	c, _ := newTestCollector(t, dataPreforkExtendedStatus)
	dimensions := shownDimensions(collectPlan(t, c, newTestEngine(t, c)))

	reported := map[string]float64{
		"reqpersec/requests": 169.781, // ReqPerSec
		"bytespersec/served": 6142500, // BytesPerSec
		"bytesperreq/size":   36178.8, // BytesPerReq
	}
	unitSizes := map[string]float64{"requests/s": 1, "KiB/s": 1024, "KiB": 1024}

	for name, want := range reported {
		dimension := dimensions[name]
		require.Contains(t, unitSizes, dimension.units, name)
		assert.InDelta(t, want, dimension.value*unitSizes[dimension.units], 1e-5, name)
	}
}

// The charts and their dimensions stay, with gaps, while the server does not report a value.
func TestCollector_ChartsHaveGaps(t *testing.T) {
	c, setStatus := newTestCollector(t, dataEventExtendedStatus)
	require.NoError(t, c.Check(t.Context()))
	engine := newTestEngine(t, c)

	// The values disappear right after the detection, so even the first collection has gaps.
	setStatus([]byte("BusyWorkers: 0\nIdleWorkers: unknown\n"))
	plan := collectPlan(t, c, engine)
	dimensions := dimensionsWithValue(plan)
	require.NotEmpty(t, dimensions)
	for dimension, hasValue := range dimensions {
		assert.Equal(t, dimension == "workers/busy", hasValue, dimension)
	}

	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		plan = collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Equal(t, dimensions, dimensionsWithValue(plan))
	}

	setStatus(dataEventExtendedStatus)
	plan = collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	recovered := dimensionsWithValue(plan)
	assert.Len(t, recovered, len(dimensions))
	for dimension, hasValue := range recovered {
		assert.True(t, hasValue, dimension)
	}
}

func newTestEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

// dimensionsWithValue tells for every updated dimension whether it has a value or a gap.
func dimensionsWithValue(plan chartengine.Plan) map[string]bool {
	dimensions := make(map[string]bool)
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				dimensions[update.ChartID+"/"+value.Name] = !value.IsEmpty
			}
		}
	}
	return dimensions
}

// shownDimension is the value that a chart shows for a dimension, in the units of the chart.
type shownDimension struct {
	value float64
	units string
}

// shownDimensions returns the dimensions that a plan creates and gives a value.
func shownDimensions(plan chartengine.Plan) map[string]shownDimension {
	created := make(map[string]chartengine.CreateDimensionAction)
	shown := make(map[string]shownDimension)
	for _, action := range plan.Actions {
		switch action := action.(type) {
		case chartengine.CreateDimensionAction:
			created[action.ChartID+"/"+action.Name] = action
		case chartengine.UpdateChartAction:
			for _, value := range action.Values {
				name := action.ChartID + "/" + value.Name
				dimension, ok := created[name]
				if !ok || value.IsEmpty {
					continue
				}
				shown[name] = shownDimension{
					value: float64(value.Int64) * float64(dimension.Multiplier) / float64(dimension.Divisor),
					units: dimension.ChartMeta.Units,
				}
			}
		}
	}
	return shown
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		switch action.(type) {
		case chartengine.UpdateChartAction:
		default:
			assert.Failf(t, "charts changed", "%T: %+v", action, action)
		}
	}
}
