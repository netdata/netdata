// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/mssql.conf")
	require.NoError(t, err)

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, stateSetStates(t))
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	// Health writes the unit of the percentage chart as "%".
	alerts := collecttest.ParseHealthAlerts(health)
	for i := range alerts {
		if alerts[i].Units == "%" {
			alerts[i].Units = "percentage"
		}
	}
	module, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	assert.NoError(t, collecttest.CheckHealthAlertsMatchMetadataMetrics(alerts, module.Metrics,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		}))
}

// stateSetStates returns the states of every stateset that a full collection writes.
func stateSetStates(t *testing.T) map[string][]string {
	t.Helper()
	c, m := mockCollector(t)
	expectServer(m, "16.0", 1)
	expectAllMetrics(m)
	require.NoError(t, collectCycle(t, c, t.Context()))

	states := make(map[string][]string)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(metric string, labels metrix.LabelView, _ float64) {
			if state, ok := labels.Get(metric); ok {
				states[metric] = append(states[metric], state)
			}
		})
	return states
}

// The form submits every schema default, so each one must decode to the constructor's value.
func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		} `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))

	defaults := make(map[string]any)
	for name, property := range schema.JSONSchema.Properties {
		if property.Default != nil {
			defaults[name] = property.Default
		}
	}
	require.NotEmpty(t, defaults)
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var got Config
	require.NoError(t, json.Unmarshal(data, &got))

	want := New().Config
	creator, ok := collectorapi.DefaultRegistry.Lookup("mssql")
	require.True(t, ok)
	want.UpdateEvery = creator.UpdateEvery // the framework sets it from the registration
	want.Functions = got.Functions         // an object without its own default
	assert.Equal(t, want, got)
}
