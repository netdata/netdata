// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// A chart ID has the table and database names. These pairs are equal when the names are joined directly, or with an
// underscore.
func TestCollector_TableChartsDoNotCollide(t *testing.T) {
	type table struct{ database, name string }

	data := serverData()
	data[queryParts] = "database,table,bytes,parts,rows\nbc,a,5,1,2\nc,ab,8,1,3\nb_c,a,9,1,4\nc,a_b,11,1,5\n"

	got := make(map[string][]table)
	for _, action := range chartActions(t, newTestCollector(t, data)) {
		if chart, ok := action.(chartengine.CreateChartAction); ok && chart.Labels["table"] != "" {
			got[chart.Meta.Context] = append(
				got[chart.Meta.Context],
				table{chart.Labels["database"], chart.Labels["table"]},
			)
		}
	}

	require.NotEmpty(t, got)
	for context, tables := range got {
		assert.ElementsMatch(t, []table{{"bc", "a"}, {"c", "ab"}, {"b_c", "a"}, {"c", "a_b"}}, tables, context)
	}
}

// Without this, a chart of a counter can show the total since the server started. Only counters have these units here:
// the times that are gauges are in seconds.
func TestCollector_CounterChartsShowRates(t *testing.T) {
	var checked int
	for _, action := range chartActions(t, newTestCollector(t, serverData())) {
		dim, ok := action.(chartengine.CreateDimensionAction)
		if !ok {
			continue
		}
		units := dim.ChartMeta.Units
		if !strings.HasSuffix(units, "/s") && units != "milliseconds" && units != "microseconds" {
			continue
		}
		checked++
		assert.Equal(t, chartengine.AlgorithmIncremental, dim.Algorithm, "%s, %s", dim.ChartMeta.Context, dim.Name)
	}
	assert.NotZero(t, checked)
}

// chartActions returns what the chart engine does after the first poll.
func chartActions(t *testing.T, c *Collector) []chartengine.EngineAction {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	t.Cleanup(attempt.Abort)

	return attempt.Plan().Actions
}
