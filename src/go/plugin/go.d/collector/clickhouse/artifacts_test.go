// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)

	health, err := os.ReadFile("../../../../../health/health.d/clickhouse.conf")
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	for i, a := range alerts {
		// Health labels counts by their outcome, and sums rates over the lookup window.
		switch a.Units {
		case "preempted_queries":
			alerts[i].Units = "queries"
		case "readonly_tables":
			alerts[i].Units = "tables"
		case "rejected_inserts", "delayed_inserts":
			alerts[i].Units = "inserts/s"
		case "failures":
			alerts[i].Units = "fails/s"
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		}))
}
