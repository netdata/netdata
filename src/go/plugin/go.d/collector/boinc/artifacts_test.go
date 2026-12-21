// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	c := New()
	template := c.ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	alerts := readFile(t, "../../../../../health/health.d/boinc.conf")

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, alerts, template)
	collecttest.AssertHealthAlertsMatchMetadataWith(t, alerts, metadata, collecttest.HealthAlertsCheck{
		ChartTemplate: template,
	})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form enables retries by default. File jobs opt in.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["boinc"],
		New().Config,
		"autodetection_retry",
	)
}
