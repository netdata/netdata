// SPDX-License-Identifier: GPL-3.0-or-later

package nginxunit

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)

	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form enables retries by default. File jobs must opt in.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["nginxunit"], New().Config, "autodetection_retry")
}
