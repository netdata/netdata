// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
}

// The form submits every schema default, so each one must be the value that the code uses.
func TestConfigSchemaDefaultsMatchConstructor(t *testing.T) {
	var schema struct {
		JSONSchema struct {
			Properties map[string]struct {
				Default any `json:"default"`
			} `json:"properties"`
		} `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &schema))

	defaults := make(map[string]any)
	for name, property := range schema.JSONSchema.Properties {
		if property.Default != nil {
			defaults[name] = property.Default
		}
	}
	data, err := json.Marshal(defaults)
	require.NoError(t, err)
	var fromSchema Config
	require.NoError(t, json.Unmarshal(data, &fromSchema))

	// The framework sets these two before it decodes a job.
	want := New().Config
	want.UpdateEvery = collectorapi.UpdateEvery
	want.AutoDetectionRetry = collectorapi.AutoDetectionRetry
	assert.Equal(t, want, fromSchema)
}

// The query timing chart is the only one that the configuration does not define.
func TestMetadataDocumentsQueryTiming(t *testing.T) {
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	module, err := collecttest.DecodeMetadataModule(data, "")
	require.NoError(t, err)

	charts := make(map[string]charttpl.Chart)
	for _, driver := range supportedDrivers {
		groups, err := charttpl.NormalizeGroups([]charttpl.Group{queryDurationCharts(driver)})
		require.NoError(t, err)
		for _, chart := range groups[0].Charts {
			charts["sql."+chart.Context] = chart
		}
	}
	assert.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(module.Metrics, charts, nil))
}

// Every example on the integration page must start as it is, and open in the form.
func TestMetadataExamples(t *testing.T) {
	data, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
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
	require.NoError(t, yaml.Unmarshal(data, &metadata))
	require.Len(t, metadata.Modules, 1)
	examples := metadata.Modules[0].Setup.Configuration.Examples.List
	require.NotEmpty(t, examples)

	form := compileForm(t)
	for _, example := range examples {
		t.Run(example.Name, func(t *testing.T) {
			var config struct {
				Jobs []Config `yaml:"jobs"`
			}
			require.NoError(t, yaml.UnmarshalStrict([]byte(example.Config), &config))
			require.NotEmpty(t, config.Jobs)

			for _, job := range config.Jobs {
				c := New()
				timeout := c.Timeout
				c.Config = job
				c.UpdateEvery, c.Timeout = collectorapi.UpdateEvery, timeout
				require.NoError(t, c.Init(t.Context()))
				c.Cleanup(t.Context())

				data, err := json.Marshal(c.Configuration())
				require.NoError(t, err)
				var submitted any
				require.NoError(t, json.Unmarshal(data, &submitted))
				assert.NoError(t, form.Validate(submitted))
			}
		})
	}
}

func compileForm(t *testing.T) *jsonschema.Schema {
	t.Helper()
	var form struct {
		JSONSchema any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(configSchema), &form))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("form.json", form.JSONSchema))
	schema, err := compiler.Compile("form.json")
	require.NoError(t, err)
	return schema
}
