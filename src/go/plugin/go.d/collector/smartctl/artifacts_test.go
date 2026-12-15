// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMetadataDocumentsCharts(t *testing.T) {
	// The attribute rows are templates. Check them against the charts of one
	// attribute the SATA fixtures report: Temperature_Celsius, unit Celsius.
	const (
		attrPrefix  = "device_smart_attr_"
		attrName    = "Temperature_Celsius"
		attrContext = "temperature_celsius"
		attrUnit    = "Celsius"
	)

	// The V1 fixture comparison covers vendor-specific contexts and units.
	fixed := make(map[string]charttpl.Chart)
	attribute := make(map[string]charttpl.Chart)
	for _, mock := range []*mockSmartctlCliExec{prepareMockOkTypeSata(), prepareMockOkTypeScsi(), prepareMockSSD()} {
		collr := New()
		collr.exec = mock
		collr.NoCheckPowerMode = "never"
		newTestJob(t, collr).collect(t)
		for _, entry := range collr.ChartTemplateSet().Entries() {
			for _, group := range entry.Groups {
				for _, chart := range group.Charts {
					context := entry.ContextNamespace + "." + chart.Context
					switch {
					case strings.HasPrefix(chart.Context, attrPrefix+attrContext):
						attribute[context] = chart
					case !strings.HasPrefix(chart.Context, attrPrefix):
						fixed[context] = chart
					}
				}
			}
		}
	}

	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	mod, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)

	var fixedRows, attributeRows []collecttest.MetadataMetric
	for _, row := range mod.Metrics {
		if !strings.Contains(row.Name, "{attribute_name}") {
			fixedRows = append(fixedRows, row)
			continue
		}
		row.Name = strings.ReplaceAll(row.Name, "{attribute_name}", attrContext)
		row.Description = strings.ReplaceAll(row.Description, "{attribute_name}", attrName)
		row.Unit = strings.ReplaceAll(row.Unit, "{attribute_unit}", attrUnit)
		dims := make([]string, 0, len(row.Dimensions))
		for _, dim := range row.Dimensions {
			dims = append(dims, strings.ReplaceAll(dim, "{attribute_name}", attrContext))
		}
		row.Dimensions = dims
		attributeRows = append(attributeRows, row)
	}

	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(fixedRows, fixed, nil))
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(attributeRows, attribute, nil))
}

func TestConfigSchemaMatchesMetadata(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		} `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))

	defaults := map[string]any{}
	for name, prop := range schema.JSONSchema.Properties {
		if prop.Default != nil {
			defaults[name] = prop.Default
		}
	}
	require.NotEmpty(t, defaults)
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	// The framework sets update_every in every job config, from the module
	// Defaults, before the collector decodes it.
	want := New().Config
	want.UpdateEvery = collectorapi.DefaultRegistry["smartctl"].Defaults.UpdateEvery
	assert.Equal(t, want, fromSchema)
}

// The functions section mirrors the Functions: ids, parameters and returned
// columns. No device matches the selector, so the device options are the
// static ones the section documents.
func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collr := New()
	collr.DeviceSelector = "/dev/none"
	sr, err := collr.initDeviceSelector()
	require.NoError(t, err)
	collr.deviceSr = sr
	collr.exec = prepareMockOkTypeSata()
	_, err = newTestJob(t, collr).cycle(t)
	require.ErrorContains(t, err, "no metrics collected") // the snapshot is published before this check
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Context:       t.Context(),
		Module:        "smartctl",
		Methods:       smartctlMethods(),
		Handler:       collr.funcRouter,
		JobSelectable: true,
	})
}
