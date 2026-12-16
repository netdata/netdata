// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"errors"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ChartTemplateYAML(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	spec, err := charttpl.DecodeYAML([]byte(template))
	require.NoError(t, err)
	require.NoError(t, spec.Validate())
	_, err = chartengine.Compile(spec, 1)
	require.NoError(t, err)

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/portcheck.conf")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)

	// Percentage lookups derive their own output units. Check their inputs in the source chart's unit.
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		if strings.Contains(alert.Lookup, " percentage ") {
			alerts[i].Units = "boolean"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{ChartTemplate: template}))
}

func TestCollector_UDPChartGaps(t *testing.T) {
	c := New()
	c.Host = "localhost"
	c.Ports = []int{80}
	c.UDPPorts = []int{53}
	c.dialTCP = func(_, _ string, _ time.Duration) (net.Conn, error) { return nil, nil }
	var udpErr error
	c.scanUDP = func(string, time.Duration) (bool, error) { return true, udpErr }
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	udpCharts := make(map[string]bool)
	// Miss the first scheduled reading and stay unavailable past chart expiry and store retention.
	udpErr = errors.New("unavailable")
	const missedPolls = 21
	for i := 0; i <= missedPolls; i++ {
		if i == missedPolls {
			udpErr = nil
		}
		require.NoError(t, collectCycle(t, c, t.Context()))
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		plan := attempt.Plan()
		require.NoError(t, attempt.Commit())

		updated := make(map[string]bool)
		for _, action := range plan.Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.Zero(t, i, "chart created late or recreated")
				port := a.Labels["port"]
				require.Contains(t, []string{"53", "80"}, port)
				assert.Equal(t, map[string]string{"host": c.Host, "port": port}, a.Labels)
				if port == "53" {
					udpCharts[a.ChartID] = true
				}
			case chartengine.RemoveChartAction:
				t.Fatalf("unexpected chart removal: %s", a.ChartID)
			case chartengine.UpdateChartAction:
				if udpCharts[a.ChartID] {
					updated[a.ChartID] = true
					require.NotEmpty(t, a.Values)
					for _, v := range a.Values {
						assert.Equal(t, udpErr != nil, v.IsEmpty, a.ChartID)
					}
				}
			}
		}
		require.NotEmpty(t, udpCharts)
		assert.Equal(t, udpCharts, updated)
	}
}
