// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	c := New()
	tmpl := c.ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/memcached.conf")

	collecttest.AssertChartTemplateSchema(t, tmpl)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, tmpl, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, tmpl)

	// The alerts derive utilization, fill rate and time remaining from cache sizes in MiB.
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		switch alert.Units {
		case "%", "MiB/hour", "hours":
			alerts[i].Units = "MiB"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	require.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: tmpl,
		}))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form enables retries by default, while file jobs opt in.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["memcached"],
		New().Config,
		"autodetection_retry",
	)
}
