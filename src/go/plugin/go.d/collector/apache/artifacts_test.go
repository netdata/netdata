// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	for _, id := range []string{"collector-go.d.plugin-apache", "collector-go.d.plugin-httpd"} {
		module, err := collecttest.DecodeMetadataModule(metadata, id)
		require.NoError(t, err)
		assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil), id)
	}
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["apache"], New().Config)
}
