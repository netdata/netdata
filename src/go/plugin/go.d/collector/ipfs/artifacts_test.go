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
		collecttest.HealthAlertsCheck{ChartTemplate: template}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form omits the hidden method, leaving the constructor's POST in place.
	// Only the form enables detection retries by default.
	defaults := New().Config
	defaults.Method = ""
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["ipfs"], defaults, "autodetection_retry")
}
