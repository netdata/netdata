// SPDX-License-Identifier: GPL-3.0-or-later

package catalog

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// A profile metric chart must not collide with a chart of the collector's base template, so every base chart
// ID and context must be reserved.
func TestBuiltInProfileMetricChartsReserveBaseTemplateCharts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "charts.yaml"))
	require.NoError(t, err)
	charts, err := collecttest.ChartTemplateCharts(string(raw))
	require.NoError(t, err)
	require.NotEmpty(t, charts)

	for chartContext, chart := range charts {
		assert.Truef(t, builtInProfileMetricChartIDs[chart.ID], "base chart id %q is not reserved", chart.ID)
		assert.Truef(t, builtInProfileMetricChartContexts[chartContext], "base chart context %q is not reserved",
			chartContext)
	}
}
