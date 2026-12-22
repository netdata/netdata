// SPDX-License-Identifier: GPL-3.0-or-later

package collecttest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// flatArtifacts writes a tab-less form and a metadata document that documents `documented`.
func flatArtifacts(t *testing.T, documented string) (schemaPath, metadataPath string) {
	t.Helper()
	dir := t.TempDir()
	schemaPath = filepath.Join(dir, "config_schema.json")
	metadataPath = filepath.Join(dir, "metadata.yaml")
	require.NoError(t, os.WriteFile(schemaPath, []byte(`{
  "jsonSchema": {
    "type": "object",
    "properties": {
      "update_every": {"type": "integer", "description": "Data collection interval in seconds.", "default": 60},
      "verbose": {"type": "boolean", "description": "Log every request.", "default": false}
    }
  },
  "uiSchema": {}
}`), 0o600))
	require.NoError(t, os.WriteFile(metadataPath, []byte("modules:\n  - setup:\n      configuration:\n        options:\n          list:\n"+documented), 0o600))
	return schemaPath, metadataPath
}

const flatAligned = `            - name: update_every
              description: Data collection interval in seconds.
              default_value: 60
            - name: verbose
              description: Log every request.
              default_value: no
`

func TestAssertConfigSchemaMatchesMetadata_FlatForm(t *testing.T) {
	tests := map[string]struct {
		documented string
		defaults   bool
		wantFail   bool
	}{
		"aligned":           {documented: flatAligned},
		"aligned, defaults": {documented: flatAligned, defaults: true},
		"undocumented property": {
			documented: `            - name: update_every
              description: Data collection interval in seconds.
              default_value: 60
`,
			wantFail: true,
		},
		"unknown option": {
			documented: flatAligned + `            - name: timeout
              description: Request timeout.
              default_value: 1
`,
			wantFail: true,
		},
		"description drift": {
			documented: `            - name: update_every
              description: Interval in seconds.
              default_value: 60
            - name: verbose
              description: Log every request.
              default_value: no
`,
			wantFail: true,
		},
		"default drift ignored without the option": {
			documented: `            - name: update_every
              description: Data collection interval in seconds.
              default_value: 30
            - name: verbose
              description: Log every request.
              default_value: no
`,
		},
		"default drift": {
			documented: `            - name: update_every
              description: Data collection interval in seconds.
              default_value: 30
            - name: verbose
              description: Log every request.
              default_value: no
`,
			defaults: true,
			wantFail: true,
		},
		"group on a flat form": {
			documented: `            - name: update_every
              group: General
              description: Data collection interval in seconds.
              default_value: 60
            - name: verbose
              description: Log every request.
              default_value: no
`,
			wantFail: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			schemaPath, metadataPath := flatArtifacts(t, test.documented)
			probe := runProbe(t, func(t testing.TB) {
				AssertConfigSchemaMatchesMetadataWith(t, schemaPath, metadataPath, ConfigSchemaCheck{
					Defaults: test.defaults,
				})
			})
			require.Equal(t, test.wantFail, probe.failed, "failures: %v", probe.messages)
		})
	}
}

type formConfig struct {
	UpdateEvery        int    `json:"update_every"`
	AutoDetectionRetry int    `json:"autodetection_retry"`
	Address            string `json:"address"`
	Limits             struct {
		Rows int `json:"rows"`
	} `json:"limits"`
}

func TestAssertConfigSchemaDefaults(t *testing.T) {
	const (
		updateEvery = `"update_every": {"default": 1}`
		retry       = `"autodetection_retry": {"default": 0}`
		address     = `"address": {"default": "127.0.0.1"}`
		limits      = `"limits": {"properties": {"rows": {"default": 500}}}`
	)
	constructor := formConfig{
		Address: "127.0.0.1",
	}
	constructor.Limits.Rows = 500

	tests := map[string]struct {
		properties []string
		defaults   collectorapi.Defaults
		formOnly   []string
		wantFail   bool
	}{
		"equal": {
			properties: []string{updateEvery, retry, address, limits},
		},
		"zero default left out": {
			properties: []string{updateEvery, address, limits},
		},
		"property without a default and unknown to the config": {
			properties: []string{updateEvery, retry, address, limits, `"vnode": {"type": "string"}`},
		},
		"module defaults": {
			properties: []string{`"update_every": {"default": 10}`, `"autodetection_retry": {"default": 30}`, address, limits},
			defaults: collectorapi.Defaults{
				UpdateEvery:        10,
				AutoDetectionRetry: 30,
			},
		},
		"form-only default": {
			properties: []string{updateEvery, `"autodetection_retry": {"default": 60}`, address, limits},
			formOnly:   []string{"autodetection_retry"},
		},
		"different default": {
			properties: []string{updateEvery, retry, `"address": {"default": "localhost"}`, limits},
			wantFail:   true,
		},
		"missing default": {
			properties: []string{updateEvery, retry, `"address": {"type": "string"}`, limits},
			wantFail:   true,
		},
		"different nested default": {
			properties: []string{updateEvery, retry, address, `"limits": {"properties": {"rows": {"default": 100}}}`},
			wantFail:   true,
		},
		"default of another type": {
			properties: []string{updateEvery, retry, `"address": {"default": 1}`, limits},
			wantFail:   true,
		},
		"interval differs from the framework": {
			properties: []string{`"update_every": {"default": 5}`, retry, address, limits},
			wantFail:   true,
		},
		"interval differs from the module": {
			properties: []string{updateEvery, retry, address, limits},
			defaults: collectorapi.Defaults{
				UpdateEvery: 10,
			},
			wantFail: true,
		},
		"retry differs from the framework": {
			properties: []string{updateEvery, `"autodetection_retry": {"default": 60}`, address, limits},
			wantFail:   true,
		},
		"form-only default hides only its property": {
			properties: []string{updateEvery, `"autodetection_retry": {"default": 60}`, `"address": {"default": "localhost"}`, limits},
			formOnly:   []string{"autodetection_retry"},
			wantFail:   true,
		},
		"form-only default no longer differs": {
			properties: []string{updateEvery, retry, address, limits},
			formOnly:   []string{"autodetection_retry"},
			wantFail:   true,
		},
		"form-only property without a default": {
			properties: []string{updateEvery, address, limits},
			formOnly:   []string{"autodetection_retry"},
			wantFail:   true,
		},
		"no defaults": {
			properties: []string{`"address": {"type": "string"}`},
			wantFail:   true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			creator := collectorapi.Creator{
				Defaults:        test.defaults,
				JobConfigSchema: `{"jsonSchema": {"properties": {` + strings.Join(test.properties, ", ") + `}}}`,
			}
			probe := runProbe(t, func(t testing.TB) {
				AssertConfigSchemaDefaults(t, creator, constructor, test.formOnly...)
			})
			require.Equal(t, test.wantFail, probe.failed, "failures: %v", probe.messages)
		})
	}

	t.Run("no schema", func(t *testing.T) {
		probe := runProbe(t, func(t testing.TB) {
			AssertConfigSchemaDefaults(t, collectorapi.Creator{}, constructor)
		})
		require.True(t, probe.failed)
	})
}

// runProbe runs a check that may fail and returns what it reported.
func runProbe(t *testing.T, check func(t testing.TB)) *probeT {
	t.Helper()
	probe := &probeT{
		T: t,
	}
	func() {
		defer func() {
			if r := recover(); r != nil && r != probeFailNow {
				panic(r)
			}
		}()
		check(probe)
	}()
	return probe
}

// probeFailNow stops a probed check the way t.FailNow stops a test.
const probeFailNow = "FailNow"

// probeT records failures instead of failing the enclosing test.
type probeT struct {
	*testing.T
	failed   bool
	messages []string
}

func (p *probeT) Errorf(format string, args ...any) {
	p.failed = true
	p.messages = append(p.messages, format)
}

func (p *probeT) FailNow() {
	p.failed = true
	panic(probeFailNow)
}

func (p *probeT) Helper() {}
