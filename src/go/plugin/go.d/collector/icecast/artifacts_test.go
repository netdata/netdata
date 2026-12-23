// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), chartTemplateYAML, nil)
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	// The form retries detection, while a job in a file does not.
	collecttest.AssertConfigSchemaDefaults(
		t, collectorapi.DefaultRegistry["icecast"], New().Config, "autodetection_retry")
}
