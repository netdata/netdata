// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/lvm.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, map[string][]string{
		"health_state": poolStates,
	})
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The space alerts show the percentage of their charts as %. The health alerts look up the share of time in some
	// states, so their unit is not the unit of the state chart. Compare the rest of each alert, its looked-up states
	// included, with the documented metrics.
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	units := make(map[string]string)
	for _, metric := range module.Metrics {
		units[metric.Name] = metric.Unit
	}
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		if strings.Contains(alert.Lookup, " percentage ") || (alert.Units == "%" && units[alert.On] == "percentage") {
			alerts[i].Units = units[alert.On]
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["lvm"], New().Config)
}
