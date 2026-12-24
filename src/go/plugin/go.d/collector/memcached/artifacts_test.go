// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestHealthAlerts(t *testing.T) {
	health := readFile(t, "../../../../../health/health.d/memcached.conf")
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)

	module, err := collecttest.DecodeMetadataModule(readFile(t, "metadata.yaml"), "")
	require.NoError(t, err)

	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		alerts[i].Units = "MiB" // all alerts calculate their value from the cache size chart
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["memcached"], New().Config)
}
