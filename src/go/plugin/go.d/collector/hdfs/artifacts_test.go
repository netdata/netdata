// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), chartTemplateYAML, nil)
	// Alert units are derived percentages or descriptive counts, unlike the chart units.
	collecttest.AssertHealthAlertsTargetChartTemplate(
		t,
		readFile(t, "../../../../../health/health.d/hdfs.conf"),
		chartTemplateYAML,
	)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["hdfs"], New().Config)
}
