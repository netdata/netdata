// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	alerts := readFile(t, "../../../../../health/health.d/boinc.conf")
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, alerts, chartTemplateYAML)
	collecttest.AssertHealthAlertsMatchMetadataWith(t, alerts, metadata, collecttest.HealthAlertsCheck{
		ChartTemplate: chartTemplateYAML,
	})
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["boinc"], New().Config)
}
