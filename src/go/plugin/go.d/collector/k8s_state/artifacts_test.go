// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
)

// The Kubernetes Cluster State page documents every chart the collector can create.
func TestArtifacts(t *testing.T) {
	read := func(path string) []byte {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		return data
	}
	metadata := read("metadata.yaml")
	health := read("../../../../../health/health.d/k8sstate.conf")

	c := New()
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
	collecttest.AssertHealthAlertsTargetChartTemplate(t, health, template)
	collecttest.AssertHealthAlertsMatchMetadata(t, health, metadata)
}
