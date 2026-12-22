// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)

	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// Keep the existing DynCfg retry interval distinct from the file job default.
	creator := collectorapi.DefaultRegistry["openldap"]
	collecttest.AssertConfigSchemaDefaults(t, creator, New().Config, "autodetection_retry")
}
