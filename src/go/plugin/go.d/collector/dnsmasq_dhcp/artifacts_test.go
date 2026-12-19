// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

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
	health, err := os.ReadFile("../../../../../health/health.d/dnsmasq_dhcp.conf")
	require.NoError(t, err)

	c := New()
	template := c.ChartTemplateYAML()
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["dnsmasq_dhcp"], c.Config)
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)

	// The alert spells the chart's percentage unit as "%".
	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		if alerts[i].Units == "%" {
			alerts[i].Units = "percentage"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	err = collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics, collecttest.HealthAlertsCheck{})
	require.NoError(t, err)
}
