// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["supervisord"], New().Config)
}

// The templates are built at runtime, so the metadata is checked against the charts of a live group.
func TestMetadataDocumentsCharts(t *testing.T) {
	c := newTestCollector(t, &mockSupervisorClient{
		processes: processFixture(),
	})
	newPoller(t, c)()
	charts := make(map[string]charttpl.Chart)
	for _, entry := range c.ChartTemplateSet().Entries() {
		for _, group := range entry.Groups {
			for _, chart := range group.Charts {
				charts[entry.ContextNamespace+"."+chart.Context] = chart
			}
		}
	}

	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	mod, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(mod.Metrics, charts, nil))
}
