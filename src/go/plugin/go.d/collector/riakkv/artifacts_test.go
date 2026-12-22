// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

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
	health, err := os.ReadFile("../../../../../health/health.d/riakkv.conf")
	require.NoError(t, err)

	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form suggests a retry interval, while file jobs default to no retry.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["riakkv"],
		New().Config,
		"autodetection_retry",
	)
}
