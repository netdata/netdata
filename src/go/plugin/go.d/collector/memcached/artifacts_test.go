// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// As a rate, a stable number of connections is zero. A total since the start of Memcached hides what happens now.
func TestChartsShowOnlyCountersAsRates(t *testing.T) {
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)

	for context, chart := range charts {
		if chart.Algorithm == "" {
			continue // follows from the type of the metric
		}
		for _, dim := range chart.Dimensions {
			isCounter := slices.Contains(chartedCounters, dim.Selector)
			isRate := strings.Contains(chart.Algorithm, "incremental")
			assert.Equalf(t, isCounter, isRate, "%s shows %s as %s", context, dim.Selector, chart.Algorithm)
		}
	}
}

func TestHealthAlerts(t *testing.T) {
	health := readFile(t, "../../../../../health/health.d/memcached.conf")
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)

	module, err := collecttest.DecodeMetadataModule(readFile(t, "metadata.yaml"), "")
	require.NoError(t, err)

	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		alerts[i].Units = "MiB" // all alerts calculate their value from the cache size chart
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["memcached"], New().Config)
}
