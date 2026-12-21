// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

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
	health, err := os.ReadFile("../../../../../health/health.d/dns_query.conf")
	require.NoError(t, err)

	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form pre-fills example targets. File jobs require domains and default to system resolvers.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["dns_query"],
		New().Config,
		"servers",
		"domains",
	)
}
