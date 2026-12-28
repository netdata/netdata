// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package nvme

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/require"
)

func TestArtifacts(t *testing.T) {
	metadata := readFile(t, "metadata.yaml")
	health := readFile(t, "../../../../../health/health.d/nvme.conf")

	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplateYAML)
	collecttest.AssertHealthAlertsMatchMetadataWith(t, health, metadata,
		collecttest.HealthAlertsCheck{
			ChartTemplate: chartTemplateYAML,
		})
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})

	c, _ := fixtureCollector(t, "v2.11", "nvme-smart-log.json")
	require.NoError(t, collectCycle(t.Context(), c))
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Context:       t.Context(),
		Module:        "nvme",
		Methods:       nvmeMethods(),
		Handler:       c.funcRouter,
		JobSelectable: true,
	})
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["nvme"], New().Config)
}
