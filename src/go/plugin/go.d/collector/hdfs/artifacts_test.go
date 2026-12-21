// SPDX-License-Identifier: GPL-3.0-or-later

package hdfs

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	c := New()
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, nil)
	// Alert units are derived percentages or descriptive counts, unlike the chart units.
	collecttest.AssertHealthAlertsTargetChartTemplate(t, readFile(t, "../../../../../health/health.d/hdfs.conf"), template)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// DynCfg offers a retry interval while file jobs default to no retries.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["hdfs"], New().Config, "autodetection_retry")
}
