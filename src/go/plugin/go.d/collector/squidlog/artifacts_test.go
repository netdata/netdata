// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCSVFormDefault(t *testing.T) {
	var form struct {
		Schema map[string]any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(collectorapi.DefaultRegistry["squidlog"].JobConfigSchema), &form))

	// CSV settings live in the log_type dependency, outside the top-level defaults.
	node, ok := collecttest.NewSchemaResolver(form.Schema).Node("csv_config.format")
	require.True(t, ok)
	format, ok := node["default"].(string)
	require.True(t, ok)

	c := New()
	assert.Equal(t, c.CSV.Format, format)
	c.CSV.Format = format
	c.Path = "testdata/access.log"
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
}

func TestArtifacts(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml", collecttest.ConfigSchemaCheck{
		Defaults: true,
	})
	collector := New()
	tpl := collector.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, tpl)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), tpl, nil)
}
