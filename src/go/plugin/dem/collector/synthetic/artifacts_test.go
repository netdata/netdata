// SPDX-License-Identifier: GPL-3.0-or-later

package synthetic

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/dem/collector/internal/syntheticjob"
	model "github.com/netdata/netdata/go/plugins/plugin/dem/synthetic"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

// shippedModules pairs each module with its kind, integration card, form and the check of the form defaults.
var shippedModules = map[string]struct {
	kind               model.Kind
	card               string
	schema             string
	assertFormDefaults func(*testing.T)
}{
	"journey": {
		kind:   model.Journey,
		card:   "collector-dem.plugin-journey",
		schema: "config_schema_journey.json",
		assertFormDefaults: func(t *testing.T) {
			var deps Dependencies
			collecttest.AssertConfigSchemaDefaults(t, JourneyCreator(deps), NewJourney(deps).JourneyConfig)
		},
	},
	"lighthouse": {
		kind:   model.Lighthouse,
		card:   "collector-dem.plugin-lighthouse",
		schema: "config_schema_lighthouse.json",
		assertFormDefaults: func(t *testing.T) {
			var deps Dependencies
			collecttest.AssertConfigSchemaDefaults(t, LighthouseCreator(deps), NewLighthouse(deps).LighthouseConfig)
		},
	},
}

// The modules share the chart template and the metadata file; each card documents the charts, alerts and form of its
// own module.
func TestShippedArtifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, charts)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	health, err := os.ReadFile("../../../../../health/health.d/dem.conf")
	require.NoError(t, err)
	collecttest.AssertHealthAlertsTargetChartTemplateWith(t, health, charts, collecttest.HealthAlertsCheck{
		ContextPrefix: "dem_synthetic.",
	})
	templateCharts, err := collecttest.ChartTemplateCharts(charts)
	require.NoError(t, err)
	states := map[string][]string{"execution_state": syntheticjob.ExecutionStates}
	for name, module := range shippedModules {
		t.Run(name, func(t *testing.T) {
			card, err := collecttest.DecodeMetadataModule(metadata, module.card)
			require.NoError(t, err)
			require.NoError(
				t,
				collecttest.CheckMetadataMetricsMatchCharts(
					card.Metrics,
					kindCharts(templateCharts, module.kind),
					states,
				),
			)
			collecttest.AssertHealthAlertsMatchMetadataWith(t, health, metadata, collecttest.HealthAlertsCheck{
				ContextPrefix: "dem_synthetic.",
				ModuleID:      module.card,
			})
			collecttest.AssertConfigSchemaMatchesMetadataWith(t, module.schema, cardMetadata(t, metadata, module.card),
				collecttest.ConfigSchemaCheck{
					Defaults: true,
				})
			module.assertFormDefaults(t)
		})
	}
}

// kindCharts returns the template charts a job of kind can create: the shared charts directly under the collector
// namespace and the charts under the kind's own namespace.
func kindCharts(all map[string]charttpl.Chart, kind model.Kind) map[string]charttpl.Chart {
	out := map[string]charttpl.Chart{}
	for context, chart := range all {
		_, leaf, _ := strings.Cut(context, ".")
		namespace, _, nested := strings.Cut(leaf, ".")
		if !nested || model.Kind(namespace) == kind {
			out[context] = chart
		}
	}
	return out
}

// cardMetadata writes the metadata file reduced to one card. The shared form check compares every module of a file
// with one form, and this file holds two modules with their own forms.
func cardMetadata(t *testing.T, metadata []byte, id string) string {
	t.Helper()
	var doc map[string]any
	require.NoError(t, yaml.Unmarshal(metadata, &doc))
	doc["modules"] = slices.DeleteFunc(doc["modules"].([]any), func(module any) bool {
		return module.(map[string]any)["meta"].(map[string]any)["id"] != id
	})
	require.Len(t, doc["modules"], 1)
	raw, err := yaml.Marshal(doc)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "metadata.yaml")
	require.NoError(t, os.WriteFile(path, raw, 0o600))
	return path
}
