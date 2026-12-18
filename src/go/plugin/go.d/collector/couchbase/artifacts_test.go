// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	metadata := readFile(t, "metadata.yaml")
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["couchbase"], New().Config)
}
