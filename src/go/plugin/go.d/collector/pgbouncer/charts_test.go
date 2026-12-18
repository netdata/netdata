// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// A chart ID ends with the database name, so "time_app" can make one chart's ID equal to another's.
func TestCollector_DatabaseChartsDoNotCollide(t *testing.T) {
	names := []string{"app", "time_app", "utilization_app"}
	c, mock := mockCollector(t)
	mockExpect(t, mock, queryShowVersion, dataVer1170Version)
	expectDatabases(t, mock, "app | shared\ntime_app | shared\nutilization_app | orders", "")

	got := make(map[string][]string)
	for _, action := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			got[a.Meta.Context] = append(got[a.Meta.Context], a.Labels["database"])
		}
	}

	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	for context, chart := range charts {
		if chart.Instances != nil {
			assert.ElementsMatch(t, names, got[context], context)
		}
	}
}
