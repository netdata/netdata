// SPDX-License-Identifier: GPL-3.0-or-later

package opcua

import (
	"encoding/json"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/plctag"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
	collecttest.AssertHealthAlertsMatchMetadata(t,
		readFile(t, "../../../../../health/health.d/opcua.conf"), readFile(t, "metadata.yaml"))
}

func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	c := New()
	c.UpdateEvery = collectorapi.DefaultRegistry["opcua"].UpdateEvery
	c.AutoDetectionRetry = collectorapi.DefaultRegistry["opcua"].AutoDetectionRetry
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["opcua"], c.Config)
}

// The configuration defines the charts of the tags. All others are documented.
func TestMetadataDocumentsCharts(t *testing.T) {
	module, err := collecttest.DecodeMetadataModule(readFile(t, "metadata.yaml"), "")
	require.NoError(t, err)

	groups, err := charttpl.NormalizeGroups([]charttpl.Group{plctag.DeviceCharts(), serverCharts()})
	require.NoError(t, err)
	charts := make(map[string]charttpl.Chart)
	for _, group := range groups {
		for _, chart := range group.Charts {
			charts["opcua."+chart.Context] = chart
		}
	}
	assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
}

// Every example on the integration page must start as it is, and open in the form.
func TestMetadataExamples(t *testing.T) {
	var metadata struct {
		Modules []struct {
			Setup struct {
				Configuration struct {
					Examples struct {
						List []struct {
							Name   string `yaml:"name"`
							Config string `yaml:"config"`
						} `yaml:"list"`
					} `yaml:"examples"`
				} `yaml:"configuration"`
			} `yaml:"setup"`
		} `yaml:"modules"`
	}
	require.NoError(t, yaml.Unmarshal(readFile(t, "metadata.yaml"), &metadata))
	require.Len(t, metadata.Modules, 1)
	examples := metadata.Modules[0].Setup.Configuration.Examples.List
	require.NotEmpty(t, examples)

	var form struct {
		JSONSchema any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &form))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("form.json", form.JSONSchema))
	schema, err := compiler.Compile("form.json")
	require.NoError(t, err)

	for _, example := range examples {
		t.Run(example.Name, func(t *testing.T) {
			var raw struct {
				Jobs []map[string]any `yaml:"jobs"`
			}
			require.NoError(t, yaml.Unmarshal([]byte(example.Config), &raw))
			require.NotEmpty(t, raw.Jobs)

			for _, job := range raw.Jobs {
				delete(job, "name")
				data, err := yaml.Marshal(job)
				require.NoError(t, err)
				c := New()
				c.UpdateEvery = 10
				require.NoError(t, yaml.UnmarshalStrict(data, &c.Config))
				require.NoError(t, c.Init(t.Context()))
				c.Cleanup(t.Context())

				data, err = json.Marshal(c.Configuration())
				require.NoError(t, err)
				var submitted any
				require.NoError(t, json.Unmarshal(data, &submitted))
				assert.NoError(t, schema.Validate(submitted))
			}
		})
	}
}
