// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["w1sensor"], New().Config)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// The dimension is named after the sensor, so AssertMetadataDocumentsChartTemplate does not check it.
func TestMetadataDocumentsDimensionName(t *testing.T) {
	module, err := collecttest.DecodeMetadataModule(readFile(t, "metadata.yaml"), "")
	require.NoError(t, err)
	require.Len(t, module.Metrics, 1)
	require.Len(t, module.Metrics[0].Dimensions, 1)
	documented := strings.Trim(module.Metrics[0].Dimensions[0], "`")

	root := t.TempDir()
	writeSensor(t, root, "28-lab", "22500")
	c := newTestCollector(t, root)

	var names []string
	for _, action := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if dim, ok := action.(chartengine.CreateDimensionAction); ok {
			names = append(names, dim.Name)
		}
	}
	assert.Equal(t, []string{strings.ReplaceAll(documented, "{sensor_id}", "28-lab")}, names)
}
