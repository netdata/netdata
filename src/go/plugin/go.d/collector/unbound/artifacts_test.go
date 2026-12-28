// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/unbound.conf")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The page has the units of the default mode, and the charts of one thread without its number.
	c := newTestCollector(t, newFakeUnbound(t, ""), defaultConfig().Cumulative)
	charts := make(map[string]charttpl.Chart)
	for _, entry := range append(c.ChartTemplateSet().Entries(), threadTemplate(c.charts.Groups[0], "thread")) {
		for _, group := range entry.Groups {
			for _, chart := range group.Charts {
				charts[entry.ContextNamespace+"."+chart.Context] = chart
			}
		}
	}

	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
	require.NoError(t, collecttest.CheckHealthAlertsTargetCharts(
		collecttest.ParseHealthAlerts(health),
		charts,
		collecttest.HealthAlertsCheck{},
	))
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["unbound"], New().Config)
}
