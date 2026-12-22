// SPDX-License-Identifier: GPL-3.0-or-later

package rethinkdb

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
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, map[string][]string{
		"server_stats_request_status": requestStatuses,
	})
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	c := newTestCollector(t, &mockConn{
		stats: statsFixture(t),
	})
	require.NoError(t, c.Check(t.Context()))
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Module:        "rethinkdb",
		Methods:       collectorapi.DefaultRegistry["rethinkdb"].SharedFunctions(),
		Handler:       c.funcRouter,
		JobSelectable: true,
	})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["rethinkdb"], New().Config)
}
