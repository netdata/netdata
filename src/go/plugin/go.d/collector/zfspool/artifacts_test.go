// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	spec, err := charttpl.DecodeYAML([]byte(chartTemplateYAML))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["zfspool"], New().Config)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/zfs.conf")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	// The integration page uses the symbol for the chart unit "percentage".
	for ctx, ch := range charts {
		if ch.Units == "percentage" {
			ch.Units = "%"
			charts[ctx] = ch
		}
	}
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, map[string][]string{
		"pool_health_state": healthStates,
	}))

	opts := collecttest.HealthAlertsCheck{
		ContextPrefix: spec.ContextNamespace + ".",
		ChartTemplate: chartTemplateYAML,
	}
	collecttest.AssertHealthAlertsTargetChartTemplateWith(t, health, chartTemplateYAML, opts)
	alerts := collecttest.ParseHealthAlerts(health)
	// Health alerts express their state calculation in status units.
	for i, alert := range alerts {
		if alert.Units == "status" {
			alerts[i].Units = "state"
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics, opts))
}
