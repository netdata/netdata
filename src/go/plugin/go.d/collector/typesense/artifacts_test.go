// SPDX-License-Identifier: GPL-3.0-or-later

package typesense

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
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, map[string][]string{
		"health_status": healthStates,
	})

	// The DynCfg form enables detection retries by default. File jobs must opt in.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["typesense"],
		c.Config,
		"autodetection_retry",
	)
}
