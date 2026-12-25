// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/unbound.conf")
	require.NoError(t, err)
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)

	c := newTestCollector(t, New().Cumulative, &mockUnboundClient{data: dataExtendedStats})
	newPoller(t, c)()
	charts := make(map[string]charttpl.Chart)
	for _, entry := range c.ChartTemplateSet().Entries() {
		for _, group := range entry.Groups {
			for _, chart := range group.Charts {
				// The integration describes a representative thread without its numeric suffix.
				if strings.HasPrefix(entry.ID, "thread") {
					chart.Title = strings.Replace(chart.Title, "Thread"+strings.TrimPrefix(entry.ID, "thread")+" ", "Thread ", 1)
				}
				charts[entry.ContextNamespace+"."+chart.Context] = chart
			}
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
	require.NoError(t, collecttest.CheckHealthAlertsTargetCharts(collecttest.ParseHealthAlerts(health), charts, collecttest.HealthAlertsCheck{}))
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
}

func TestConfigSchemaMatchesMetadata(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadata(t, "config_schema.json", "metadata.yaml")
	// The dashboard form enables retries. File-based jobs keep the framework default.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["unbound"], New().Config, "autodetection_retry")
}
