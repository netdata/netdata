// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	cfg := New().Config
	// The form has the settings of a parser, with their defaults, in the section of its log type.
	cfg.CSV = logs.CSVConfig{}

	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["squidlog"], cfg)
}

func TestConfigSchemaCSVDefaultsMatchConstructor(t *testing.T) {
	var form struct {
		Schema map[string]any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal(readFile(t, "config_schema.json"), &form))
	resolver := collecttest.NewSchemaResolver(form.Schema)
	section, ok := resolver.Node("csv_config")
	require.True(t, ok)

	got := make(map[string]any)
	for name, property := range resolver.Properties(section) {
		got[name] = property["default"]
	}

	bs, err := json.Marshal(New().CSV)
	require.NoError(t, err)
	var want map[string]any
	require.NoError(t, json.Unmarshal(bs, &want))
	assert.Equal(t, want, got)
}
