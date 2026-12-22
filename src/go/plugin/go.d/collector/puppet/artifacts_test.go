// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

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
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The DynCfg form sets a retry interval even when file jobs default to no retry.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["puppet"], New().Config, "autodetection_retry")
}
