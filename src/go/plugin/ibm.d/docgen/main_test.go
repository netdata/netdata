package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

func TestGenerateMetadataSerializesPageDescription(t *testing.T) {
	tests := map[string]string{
		"internal colon": "Monitor service health by state: ready, degraded, and failed across reliable production systems.",
		// The shared schema rejects multiline descriptions later. Docgen must
		// still serialize source YAML safely so validation receives valid YAML.
		"multiline rejected by central schema": "Monitor service health across reliable production systems.\nTrack degraded states.",
	}
	for name, pageDescription := range tests {
		t.Run(name, func(t *testing.T) {
			testGenerateMetadataSerializesPageDescription(t, pageDescription)
		})
	}
}

func testGenerateMetadataSerializesPageDescription(t *testing.T, pageDescription string) {
	t.Helper()
	dir := t.TempDir()
	contextsPath := filepath.Join(dir, "contexts.yaml")
	configPath := filepath.Join(dir, "config.go")
	initPath := filepath.Join(dir, "init.go")
	modulePath := filepath.Join(dir, "module.yaml")

	writeTestFile(t, contextsPath, "{}\n")
	writeTestFile(t, configPath, "package fixture\n\ntype Config struct {\n\tEndpoint string `yaml:\"endpoint,omitempty\" json:\"endpoint\"`\n}\n")
	writeTestFile(t, initPath, "package fixture\n\nfunc defaultConfig() Config {\n\treturn Config{Endpoint: \"\"}\n}\n")
	writeTestFile(t, modulePath, "name: fixture\n"+
		"display_name: Fixture\n"+
		"page_description: "+string(mustYAML(t, pageDescription))+
		`description: |
  Monitor fixture service health and performance.
icon: fixture.svg
categories:
  - data-collection.generic
link: https://example.com
ha_identity: A job is identified by the host and port of `+"`endpoint`"+`.
`)

	generator := &DocGenerator{
		ModuleName:  "fixture",
		ContextFile: contextsPath,
		ConfigFile:  configPath,
		OutputDir:   dir,
		ModuleInfo:  modulePath,
	}
	if err := generator.Generate(); err != nil {
		t.Fatalf("docgen failed: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "metadata.yaml"))
	if err != nil {
		t.Fatalf("read generated metadata: %v", err)
	}

	var metadata struct {
		Modules []struct {
			Meta struct {
				MonitoredInstance struct {
					Description string `yaml:"description"`
				} `yaml:"monitored_instance"`
			} `yaml:"meta"`
		} `yaml:"modules"`
	}
	if err := yaml.Unmarshal(data, &metadata); err != nil {
		t.Fatalf("parse generated metadata: %v\n%s", err, data)
	}
	if len(metadata.Modules) != 1 {
		t.Fatalf("generated %d modules, want 1", len(metadata.Modules))
	}
	if got := metadata.Modules[0].Meta.MonitoredInstance.Description; got != pageDescription {
		t.Fatalf("generated page description %q, want %q", got, pageDescription)
	}
}

func TestGenerateConfigSchemaNilSliceDefault(t *testing.T) {
	dir := t.TempDir()
	contextsPath := filepath.Join(dir, "contexts.yaml")
	configPath := filepath.Join(dir, "config.go")
	initPath := filepath.Join(dir, "init.go")
	modulePath := filepath.Join(dir, "module.yaml")

	writeTestFile(t, contextsPath, "{}\n")
	writeTestFile(t, configPath, "package fixture\n\ntype Config struct {\n"+
		"\tEndpoint string `yaml:\"endpoint,omitempty\" json:\"endpoint\"`\n"+
		"\tJobs []string `yaml:\"jobs,omitempty\" json:\"jobs\"`\n"+
		"}\n")
	writeTestFile(t, initPath, "package fixture\n\nfunc defaultConfig() Config {\n\treturn Config{Endpoint: \"\", Jobs: nil}\n}\n")
	writeTestFile(t, modulePath, `name: fixture
display_name: Fixture
description: |
  Monitor fixture service health and performance.
icon: fixture.svg
categories:
  - data-collection.generic
link: https://example.com
ha_identity: A job is identified by the host and port of `+"`endpoint`"+`.
`)

	generator := &DocGenerator{
		ModuleName:  "fixture",
		ContextFile: contextsPath,
		ConfigFile:  configPath,
		OutputDir:   dir,
		ModuleInfo:  modulePath,
	}
	if err := generator.Generate(); err != nil {
		t.Fatalf("docgen failed: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(dir, "config_schema.json"))
	if err != nil {
		t.Fatalf("read generated schema: %v", err)
	}
	var schema struct {
		JSONSchema struct {
			Properties map[string]map[string]any `json:"properties"`
		} `json:"jsonSchema"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatalf("parse generated schema: %v\n%s", err, data)
	}
	jobs, ok := schema.JSONSchema.Properties["jobs"]
	if !ok {
		t.Fatalf("jobs property missing from schema:\n%s", data)
	}
	def, ok := jobs["default"].([]any)
	if !ok || len(def) != 0 {
		t.Fatalf("jobs default = %#v, want an empty array", jobs["default"])
	}
}

func TestGenerateOffersHA(t *testing.T) {
	dir := t.TempDir()
	contextsPath := filepath.Join(dir, "contexts.yaml")
	configPath := filepath.Join(dir, "config.go")
	modulePath := filepath.Join(dir, "module.yaml")
	writeTestFile(t, contextsPath, "{}\n")
	writeTestFile(t, configPath, "package fixture\n\ntype Config struct {\n"+
		"\tVnode string `yaml:\"vnode,omitempty\" json:\"vnode\"`\n"+
		"\tEndpoint string `yaml:\"endpoint,omitempty\" json:\"endpoint\"`\n}\n")
	writeTestFile(t, filepath.Join(dir, "init.go"), "package fixture\n\nfunc defaultConfig() Config {\n"+
		"\treturn Config{Vnode: \"\", Endpoint: \"\"}\n}\n")
	writeTestFile(t, modulePath, "name: fixture\ndisplay_name: Fixture\ndescription: Monitor fixture health.\n"+
		"icon: fixture.svg\ncategories:\n  - data-collection.generic\nlink: https://example.com\n"+
		"ha_identity: A job is identified by the host and port of `endpoint`.\n")
	generator := &DocGenerator{
		ModuleName:  "fixture",
		ContextFile: contextsPath,
		ConfigFile:  configPath,
		OutputDir:   dir,
		ModuleInfo:  modulePath,
	}
	if err := generator.Generate(); err != nil {
		t.Fatalf("docgen failed: %v", err)
	}
	section := ownershipunit.JobForm()

	var form struct {
		JSONSchema struct {
			Properties map[string]any `json:"properties"`
			AllOf      []any          `json:"allOf"`
		} `json:"jsonSchema"`
		UISchema map[string]any `json:"uiSchema"`
	}
	readJSON(t, filepath.Join(dir, "config_schema.json"), &form)
	if !reflect.DeepEqual(form.JSONSchema.Properties["ha"], section.Property) {
		t.Errorf("ha property differs from ownershipunit.JobForm")
	}
	if !reflect.DeepEqual(form.UISchema["ha"], section.UISchema) {
		t.Errorf("uiSchema.ha differs from ownershipunit.JobForm")
	}
	if len(form.JSONSchema.AllOf) != 1 || !reflect.DeepEqual(form.JSONSchema.AllOf[0], section.VnodeRule) {
		t.Errorf("allOf = %v, want the vnode rule", form.JSONSchema.AllOf)
	}
	tabs, _ := form.UISchema["ui:options"].(map[string]any)["tabs"].([]any)
	var fields []any
	for _, tab := range tabs {
		if list := tab.(map[string]any)["fields"].([]any); slices.Contains(list, any("vnode")) {
			fields = list
		}
	}
	if i := slices.Index(fields, any("vnode")); i < 0 || i+1 >= len(fields) || fields[i+1] != "ha" {
		t.Errorf("ha does not follow vnode on its tab: %v", fields)
	}

	var metadata struct {
		Modules []struct {
			Setup struct {
				Configuration struct {
					Options struct {
						List []struct {
							Name                string `yaml:"name"`
							Description         string `yaml:"description"`
							DetailedDescription string `yaml:"detailed_description"`
						} `yaml:"list"`
					} `yaml:"options"`
				} `yaml:"configuration"`
			} `yaml:"setup"`
		} `yaml:"modules"`
	}
	data, err := os.ReadFile(filepath.Join(dir, "metadata.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &metadata); err != nil {
		t.Fatalf("parse generated metadata: %v\n%s", err, data)
	}
	options := metadata.Modules[0].Setup.Configuration.Options.List
	i := slices.IndexFunc(options, func(o struct {
		Name                string `yaml:"name"`
		Description         string `yaml:"description"`
		DetailedDescription string `yaml:"detailed_description"`
	}) bool {
		return o.Name == "ha"
	})
	if i < 0 {
		t.Fatalf("metadata has no ha option:\n%s", data)
	}
	if options[i].Description != section.Property["description"] {
		t.Errorf("ha description %q differs from the form's", options[i].Description)
	}
	if got := strings.TrimSpace(options[i].DetailedDescription); got != "A job is identified by the host and port of `endpoint`." {
		t.Errorf("ha detailed_description = %q", got)
	}
}

func readJSON(t *testing.T, path string, into any) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func mustYAML(t *testing.T, value string) []byte {
	t.Helper()
	data, err := yaml.Marshal(value)
	if err != nil {
		t.Fatalf("marshal fixture YAML: %v", err)
	}
	return data
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
