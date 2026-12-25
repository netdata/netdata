// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/zfs.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, map[string][]string{
		"pool_health_state": healthStates,
		"vdev_health_state": healthStates,
	})
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// The file also has an alert for the ZFS charts of another collector.
	opts := collecttest.HealthAlertsCheck{
		ContextPrefix: "zfspool.",
		ChartTemplate: chartTemplateYAML,
	}
	collecttest.AssertHealthAlertsTargetChartTemplateWith(t, health, chartTemplateYAML, opts)
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		switch alert.Units {
		case "%":
			alerts[i].Units = "percentage"
		case "status":
			alerts[i].Units = "state"
		}
	}
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics, opts))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["zfspool"], New().Config)
}
