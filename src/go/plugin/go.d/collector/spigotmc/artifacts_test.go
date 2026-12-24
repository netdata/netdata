// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.NewChartEngine(t, New())
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), chartTemplateYAML, nil)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form retries a failed detection by default. Jobs in files opt in.
	collecttest.AssertConfigSchemaDefaults(
		t, collectorapi.DefaultRegistry["spigotmc"], New().Config, "autodetection_retry",
	)
}
