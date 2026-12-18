// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	charts, err := collecttest.ChartTemplateCharts(template)
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(readFile(t, "metadata.yaml"), "")
	require.NoError(t, err)

	// The integration spells out the percent sign used on the wire.
	for i, metric := range module.Metrics {
		if metric.Unit == "percentage" {
			module.Metrics[i].Unit = "%"
		}
	}
	assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))

	// DynCfg enables retries by default. File jobs must opt in.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["couchbase"], New().Config, "autodetection_retry")
}
