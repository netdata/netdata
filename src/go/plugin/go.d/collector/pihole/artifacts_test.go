// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/pihole.conf")
	template := New().ChartTemplateYAML()

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadataWith(t, health, metadata, collecttest.HealthAlertsCheck{
		ChartTemplate: template,
	})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	cfg := New().Config
	// The form spells out the HTTP port and sets a retry interval for jobs created there.
	cfg.URL += ":80"
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["pihole"], cfg, "autodetection_retry")
}
