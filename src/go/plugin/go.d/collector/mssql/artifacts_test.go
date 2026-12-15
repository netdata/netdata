// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return data
	}
	metadata := read("metadata.yaml")
	health := read("../../../../../health/health.d/mssql.conf")
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertConfigSchemaMatchesMetadataWith(
		t,
		"config_schema.json",
		"metadata.yaml",
		collecttest.ConfigSchemaCheck{Defaults: true},
	)

	// Health spells the transaction log chart's percentage unit as "%".
	alerts := collecttest.ParseHealthAlerts(health)
	for i, a := range alerts {
		if a.Units == "%" {
			alerts[i].Units = "percentage"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(
		t,
		collecttest.CheckHealthAlertsMatchMetadataMetrics(
			alerts,
			module.Metrics,
			collecttest.HealthAlertsCheck{ChartTemplate: template},
		),
	)
}
