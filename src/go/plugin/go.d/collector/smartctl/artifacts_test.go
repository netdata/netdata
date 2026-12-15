// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMetadataDocumentsCharts(t *testing.T) {
	// The V1 fixture comparison covers vendor-specific contexts and units.
	fixed := make(map[string]charttpl.Chart)
	for _, mock := range []*mockSmartctlCliExec{prepareMockOkTypeSata(), prepareMockOkTypeScsi(), prepareMockSSD()} {
		collr := New()
		collr.exec = mock
		collr.NoCheckPowerMode = "never"
		newTestJob(t, collr).collect(t)
		for _, entry := range collr.ChartTemplateSet().Entries() {
			for _, group := range entry.Groups {
				for _, chart := range group.Charts {
					if !strings.HasPrefix(chart.Context, "device_smart_attr_") {
						fixed[entry.ContextNamespace+"."+chart.Context] = chart
					}
				}
			}
		}
	}
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	mod, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	metrics := slices.DeleteFunc(mod.Metrics, func(m collecttest.MetadataMetric) bool {
		return strings.Contains(m.Name, "{attribute_name}")
	})
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(metrics, fixed, nil))
}
