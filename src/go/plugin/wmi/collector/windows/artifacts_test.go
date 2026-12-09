// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"maps"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestChartTemplateAndMetadata(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	// The ping charts reuse the go.d ping collector's contexts for its alerts,
	// which state their own units (ms, %, up/down), so only targets are checked.
	// WMI sends default-size probes, so it has no local MTU errors chart.
	ping, err := os.ReadFile("../../../../../health/health.d/ping.conf")
	require.NoError(t, err)
	pingAlerts := slices.DeleteFunc(collecttest.ParseHealthAlerts(ping), func(alert collecttest.HealthAlert) bool {
		return alert.On == "ping.host_local_mtu_errors"
	})
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckHealthAlertsTargetCharts(pingAlerts, charts, collecttest.HealthAlertsCheck{}))
	// WMI's own alerts on the host's charts. The clock offset alert converts
	// the chart's milliseconds to seconds, so the documentation check covers
	// the time sync alert only.
	alerts, err := os.ReadFile("../../../../../health/health.d/wmi.plugin.conf")
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplateWith(t, alerts, chartTemplateYAML, collecttest.HealthAlertsCheck{
		ContextPrefix: "wmi.",
	})
	collecttest.AssertHealthAlertsMatchMetadataWith(t, alerts, metadata, collecttest.HealthAlertsCheck{
		ContextPrefix: "wmi.clock_sync_",
		ChartTemplate: chartTemplateYAML,
	})
}

func TestConfigSchemaAndMetadata(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// TestMetadataDocumentsChartLabels requires every metadata scope to document
// exactly the labels the job publishes on the charts of its metrics. A label
// that some instances leave out, such as a disk's mount point, counts once.
func TestMetadataDocumentsChartLabels(t *testing.T) {
	published := make(map[string][]string)
	for _, chart := range publishedCharts(t) {
		keys := slices.AppendSeq(published[chart.context], maps.Keys(chart.labels))
		slices.Sort(keys)
		published[chart.context] = slices.Compact(keys)
	}
	for context, keys := range published {
		if keys == nil {
			published[context] = []string{}
		}
	}

	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	var doc struct {
		Modules []struct {
			Metrics struct {
				Scopes []struct {
					Labels []struct {
						Name string `yaml:"name"`
					} `yaml:"labels"`
					Metrics []struct {
						Name string `yaml:"name"`
					} `yaml:"metrics"`
				} `yaml:"scopes"`
			} `yaml:"metrics"`
		} `yaml:"modules"`
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	require.Len(t, doc.Modules, 1)

	documented := make(map[string][]string)
	for _, scope := range doc.Modules[0].Metrics.Scopes {
		labels := []string{}
		for _, label := range scope.Labels {
			labels = append(labels, label.Name)
		}
		slices.Sort(labels)
		for _, metric := range scope.Metrics {
			documented[metric.Name] = labels
		}
	}
	assert.Equal(t, published, documented)
}
