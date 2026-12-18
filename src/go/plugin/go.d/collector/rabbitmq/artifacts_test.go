// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	alerts := readFile(t, "../../../../../health/health.d/rabbitmq.conf")

	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, alerts, template)
	collecttest.AssertHealthAlertsMatchMetadataWith(
		t,
		alerts,
		metadata,
		collecttest.HealthAlertsCheck{
			ChartTemplate: template,
		},
	)
}
