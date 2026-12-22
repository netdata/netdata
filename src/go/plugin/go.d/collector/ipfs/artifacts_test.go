// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/ipfs.conf")
	c := New()
	template := c.ChartTemplateYAML()

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The alert spells the chart's percent unit as "%".
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		if alert.Units == "%" {
			alerts[i].Units = "percent"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	defaults := New().Config
	// The form hides the method and gives it no default, so a saved job keeps the constructor's POST.
	defaults.Method = ""
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["ipfs"], defaults)
}
