// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/apcupsd.conf")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The alerts state "%" for the percentage charts and "seconds ago" for the age of the status chart. Compare
	// their lookups against the units of the charts they read.
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		switch alert.Units {
		case "%":
			alerts[i].Units = "percent"
		case "seconds ago":
			alerts[i].Units = "status"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["apcupsd"], New().Config)
}
