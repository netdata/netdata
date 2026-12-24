// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadata(t, "config_schema.json", "metadata.yaml")
	collecttest.AssertChartTemplateSchema(t, baseCharts)
	// One instance per configured chart kind lets the artifact checker
	// compare by context. Multi-instance routing is exercised on full logs.
	c := New()
	c.LogType = logs.TypeJSON
	c.URLPatterns = []userPattern{{Name: "api", Match: "* *"}}
	c.CustomFields = []customField{{Name: "category", Patterns: []userPattern{{Name: "all", Match: "* *"}}}}
	c.CustomTimeFields = []customTimeField{{Name: "duration", Histogram: []float64{.1}}}
	c.CustomNumericFields = []customNumericField{{Name: "size", Units: "bytes"}}
	startLog(t, c, `{"status":200,"duration":"0.1","size":100,"category":"test"}`+"\n")
	tpl := c.ChartTemplateYAML()
	metadata := readFile(t, "metadata.yaml")
	metadata = bytes.ReplaceAll(metadata, []byte("Custom Field {{field_name}}"), []byte("Custom Field category"))
	metadata = bytes.ReplaceAll(
		metadata,
		[]byte(`Custom Time Field "{{field_name}}"`),
		[]byte(`Custom Time Field "duration"`),
	)
	metadata = bytes.ReplaceAll(metadata, []byte("{{field_name}}"), []byte("size"))
	metadata = bytes.ReplaceAll(metadata, []byte("{{units}}"), []byte("bytes"))
	health := readFile(t, "../../../../../health/health.d/web_log.conf")
	collecttest.AssertChartTemplateSchema(t, tpl)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, tpl, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, tpl)
	// The stock alerts calculate ratios or window totals from rates and use
	// "ms" for milliseconds. Check their dimensions against the source units.
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	alerts := collecttest.ParseHealthAlerts(health)
	for i, alert := range alerts {
		switch alert.Units {
		case "%", "requests":
			alerts[i].Units = "requests/s"
		case "ms":
			alerts[i].Units = "milliseconds"
		}
	}
	require.NoError(
		t,
		collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics, collecttest.HealthAlertsCheck{
			ChartTemplate: tpl,
		}),
	)
}
