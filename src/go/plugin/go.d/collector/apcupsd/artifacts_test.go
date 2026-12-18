// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/apcupsd.conf")
	template := New().ChartTemplateYAML()

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)

	// Compare the lookup against its source unit. The age alert measures elapsed time on the status chart.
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
			ChartTemplate: template,
		}))
}
