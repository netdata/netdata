// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

const healthPath = "../../../../../health/health.d/isc_dhcpd.conf"

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile(healthPath)
	require.NoError(t, err)

	c := New()
	tpl := c.ChartTemplateYAML()
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["isc_dhcpd"], c.Config)
	collecttest.AssertChartTemplateSchema(t, tpl)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, tpl, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, tpl)

	// The health template spells the chart's percent unit as "%".
	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		if alerts[i].Units == "%" {
			alerts[i].Units = "percent"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: tpl,
		}))
}

// Compare what the alert sees after chart scaling with the occupied fraction of each configured pool.
func TestCollector_PoolUtilizationChartsArePercent(t *testing.T) {
	c := New()
	c.LeasesPath = "testdata/dhcpd.leases_ipv4"
	c.Pools = []PoolConfig{
		{Name: "office.lan", Networks: "192.168.3.0/25"},
		{Name: "office wifi", Networks: "10.254.251.0/24"},
		{Name: `lab\a`, Networks: "192.168.3.10-192.168.3.13"},
		{Name: "lab_a", Networks: "192.0.2.0/24"},
	}
	require.NoError(t, c.Init(t.Context()))

	health, err := os.ReadFile(healthPath)
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	require.NotEmpty(t, alerts)
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	pools := make(map[string]string)
	scale := make(map[string]float64)
	got := make(map[string]float64)
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if a.Meta.Context == alerts[0].On {
				pools[a.ChartID] = a.Labels["dhcp_pool_name"]
			}
		case chartengine.CreateDimensionAction:
			scale[a.ChartID] = float64(a.Multiplier) / float64(a.Divisor)
		case chartengine.UpdateChartAction:
			if name, ok := pools[a.ChartID]; ok {
				for _, v := range a.Values {
					require.False(t, v.IsEmpty)
					got[name] = float64(v.Int64) * scale[a.ChartID]
				}
			}
		}
	}
	// The IPv4 CIDRs exclude network and broadcast addresses. Explicit ranges include both ends.
	want := map[string]float64{"office.lan": 200.0 / 126, "office wifi": 100.0 / 254, "lab/a": 50, "lab_a": 0}
	assert.InDeltaMapValues(t, want, got, 0.01)
}
