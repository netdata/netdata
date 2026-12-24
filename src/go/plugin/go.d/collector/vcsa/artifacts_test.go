// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	c := New()
	template := c.ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/vcsa.conf")

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
}
