// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["yugabytedb"], New().Config)
}

// thinClientServiceMetric is from YugabyteDB 2026.1. The captured servers are older and do not have this RPC service.
const thinClientServiceMetric = `
# TYPE handler_latency_yb_tserver_ThinClientService_Perform_count counter
handler_latency_yb_tserver_ThinClientService_Perform_count{metric_id="yb.tabletserver",metric_type="server"} 1
`

func TestMetadataDocumentsCharts(t *testing.T) {
	charts := make(map[string]charttpl.Chart)
	for _, server := range []string{serverMaster, serverTServer, serverYCQL, serverYSQL} {
		metrics := string(readFile(t, "testdata/v2.23.1/"+server+"-metrics.txt"))
		if server == serverTServer {
			metrics += thinClientServiceMetric
		}
		c, _ := newTestCollector(t, metrics)
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		for _, entry := range c.ChartTemplateSet().Entries() {
			for _, group := range entry.Groups {
				for _, chart := range group.Charts {
					charts[entry.ContextNamespace+"."+chart.Context] = chart
				}
			}
		}
	}

	module, err := collecttest.DecodeMetadataModule(readFile(t, "metadata.yaml"), "")
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
}
