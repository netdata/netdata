// SPDX-License-Identifier: GPL-3.0-or-later

package collecttest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// AssertConfigSchemaMatchesMetadata checks that the DynCfg form and the generated integration doc
// describe a collector's options the same way, so an operator who reads about an option in the doc
// can find it in the UI and recognizes it there.
//
// metadata.yaml `group` becomes the doc's Group column, and config_schema.json
// `uiSchema.ui:options.tabs[].title` becomes the UI tab. For every documented option, the tab
// listing that option's root property must be the first segment of its group, and every tab must be
// named by at least one group. Tabs can only list whole top-level properties, so a group that
// refines a nested concern takes the "Tab / Subgroup" form and matches on its first segment.
//
// metadata.yaml `description` becomes the doc table's Description column and the schema's
// `description` renders under the field, so the two must be the same sentence: depth that only the
// form needs goes in `ui:help`, depth that only the doc needs goes in `detailed_description`. A
// documented option the schema does not declare is drift too: the doc promises a field the form
// does not have.
//
// A form without uiSchema tabs is a flat form: the tab and group checks do not apply, and no
// documented option may set `group`, because the doc would then point at a tab that does not exist.
//
// Neither artifact is asserted against itself: each supplies the other's expected value.
//
// This is opt-in per collector because most collectors still author the two artifacts independently.
// Call it from a collector whose artifacts agree, to keep them that way.
func AssertConfigSchemaMatchesMetadata(t testing.TB, schemaPath, metadataPath string) {
	t.Helper()
	AssertConfigSchemaMatchesMetadataWith(t, schemaPath, metadataPath, ConfigSchemaCheck{})
}

// ConfigSchemaCheck selects optional comparisons for AssertConfigSchemaMatchesMetadataWith.
type ConfigSchemaCheck struct {
	// Defaults also requires every documented default_value to equal the schema default, compared
	// as the operator writes them: booleans as yes/no, numbers and strings verbatim, an absent
	// schema default as an empty default_value.
	Defaults bool
}

// AssertConfigSchemaMatchesMetadataWith is AssertConfigSchemaMatchesMetadata selected by opts.
func AssertConfigSchemaMatchesMetadataWith(t testing.TB, schemaPath, metadataPath string, opts ConfigSchemaCheck) {
	t.Helper()

	schema := readConfigSchema(t, schemaPath)
	tabbed := len(schema.tabs) > 0
	tabOfProperty, tabs := schema.tabOwners(t)
	options := readMetadataOptions(t, metadataPath, tabbed)

	for _, option := range options {
		if tabbed {
			root := rootProperty(option.Name)
			tab, ok := tabOfProperty[root]
			if !assert.Truef(t, ok, "%s: option %q has group %q, but no tab lists its %q property",
				metadataPath, option.Name, option.Group, root) {
				continue
			}
			group, _, _ := strings.Cut(option.Group, " / ")
			assert.Equalf(t, tab, group, "%s: option %q is in group %q, but %q is on the %q tab",
				metadataPath, option.Name, option.Group, root, tab)
			tabs[tab] = true
		}

		node, ok := schema.Node(option.Name)
		if !assert.Truef(t, ok, "%s: option %q is documented, but %s declares no such property",
			metadataPath, option.Name, schemaPath) {
			continue
		}
		description, _ := node["description"].(string)
		assert.Equalf(t, strings.TrimSpace(option.Description), strings.TrimSpace(description),
			"%s: option %q is described differently in the doc (%s) and the form (%s)",
			metadataPath, option.Name, metadataPath, schemaPath)
		if opts.Defaults {
			assert.Equalf(t, defaultString(node["default"]), defaultString(option.DefaultValue),
				"%s: option %q default_value differs from the form default in %s",
				metadataPath, option.Name, schemaPath)
		}
	}

	for tab, named := range tabs {
		assert.Truef(t, named, "%s: tab %q is named by no option group, so the doc cannot point at it",
			schemaPath, tab)
	}

	documented := map[string]bool{}
	for _, option := range options {
		documented[rootProperty(option.Name)] = true
	}
	for name := range schema.visibleTopLevel() {
		assert.Truef(t, documented[name], "%s: property %q is on the form but %s documents no option under it",
			schemaPath, name, metadataPath)
	}
}

// AssertConfigSchemaDefaults checks that a job created from an untouched DynCfg form gets the same config as a job that
// sets no options. The form writes its defaults into every job it creates, so a default that differs from the
// constructor changes what the job does.
//
// creator is the collector's registration, which has the schema, and constructor is New().Config. The framework sets
// update_every and autodetection_retry in every job before the collector decodes it, so these two are compared with
// what the framework sets: the creator's Defaults, or its own values without them. When the form spells a constructor
// value differently, change that field of constructor before the call.
//
// formOnly names top-level properties whose form default differs from the constructor on purpose. Naming one that has
// no default, or no longer differs, fails the check.
func AssertConfigSchemaDefaults[C any](
	t testing.TB,
	creator collectorapi.Creator,
	constructor C,
	formOnly ...string,
) {
	t.Helper()

	require.NotEmpty(t, creator.JobConfigSchema, "the collector is not registered or has no config schema")
	var schema struct {
		JSONSchema map[string]any `json:"jsonSchema"`
	}
	require.NoError(t, json.Unmarshal([]byte(creator.JobConfigSchema), &schema))
	defaults := schemaDefaults(schema.JSONSchema)
	require.NotEmpty(t, defaults, "the config schema sets no defaults")

	want := constructor
	decodeJSONValue(t, map[string]int{
		"update_every":        cmp.Or(creator.UpdateEvery, collectorapi.UpdateEvery),
		"autodetection_retry": cmp.Or(creator.AutoDetectionRetry, collectorapi.AutoDetectionRetry),
	}, &want)

	if len(formOnly) > 0 {
		var options map[string]any
		decodeJSONValue(t, want, &options)
		for _, name := range formOnly {
			require.Containsf(t, defaults, name, "form-only property %q has no default in the config schema", name)
			assert.NotEqualf(t, options[name], defaults[name], "the form default of %q equals the constructor's", name)
			defaults[name] = options[name]
		}
	}

	var got C
	decodeJSONValue(t, defaults, &got)
	assert.Equal(t, want, got, "constructor config (expected) and config schema defaults (actual)")
}

// schemaDefaults returns the defaults of an object schema's properties, nested objects included. Properties of
// conditional sections are left out: they apply only when the form shows them.
func schemaDefaults(object map[string]any) map[string]any {
	defaults := make(map[string]any)
	for name, child := range asObject(object["properties"]) {
		property := asObject(child)
		if value, ok := property["default"]; ok {
			defaults[name] = value
		} else if nested := schemaDefaults(property); len(nested) > 0 {
			defaults[name] = nested
		}
	}
	return defaults
}

// decodeJSONValue decodes the JSON form of value into out, which keeps the fields value does not have.
func decodeJSONValue(t testing.TB, value, out any) {
	t.Helper()
	data, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, out))
}

type schemaTab struct {
	Title  string   `json:"title"`
	Fields []string `json:"fields"`
}

// configSchemaDocument is a loaded config_schema.json.
type configSchemaDocument struct {
	SchemaResolver
	path string
	tabs []schemaTab
	ui   map[string]any // the uiSchema member
}

// visibleTopLevel returns the top-level properties the form renders: everything the schema declares
// or a dependencies branch reveals, minus hidden ones.
func (d configSchemaDocument) visibleTopLevel() map[string]map[string]any {
	out := d.Properties(d.Root())
	for name := range out {
		ui, _ := d.ui[name].(map[string]any)
		if ui != nil && ui["ui:widget"] == "hidden" {
			delete(out, name)
		}
	}
	return out
}

func readConfigSchema(t testing.TB, schemaPath string) configSchemaDocument {
	t.Helper()

	data, err := os.ReadFile(schemaPath)
	require.NoError(t, err)
	var doc struct {
		JSONSchema map[string]any `json:"jsonSchema"`
		UISchema   map[string]any `json:"uiSchema"`
	}
	require.NoError(t, json.Unmarshal(data, &doc))
	var tabs []schemaTab
	if options, ok := doc.UISchema["ui:options"].(map[string]any); ok {
		raw, err := json.Marshal(options["tabs"])
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &tabs))
	}
	return configSchemaDocument{
		SchemaResolver: NewSchemaResolver(doc.JSONSchema),
		path:           schemaPath,
		tabs:           tabs,
		ui:             doc.UISchema,
	}
}

// tabOwners returns the tab title owning each top-level property, plus a per-tab "was named by a
// group" ledger for the caller to fill in.
func (d configSchemaDocument) tabOwners(t testing.TB) (map[string]string, map[string]bool) {
	t.Helper()

	tabOfProperty := make(map[string]string)
	tabs := make(map[string]bool, len(d.tabs))
	for _, tab := range d.tabs {
		require.NotEmptyf(t, tab.Title, "%s has a tab with no title", d.path)
		tabs[tab.Title] = false
		for _, field := range tab.Fields {
			require.NotContainsf(t, tabOfProperty, field, "%s lists property %q on more than one tab", d.path, field)
			tabOfProperty[field] = tab.Title
		}
	}
	return tabOfProperty, tabs
}

type metadataOption struct {
	Name         string `yaml:"name"`
	Group        string `yaml:"group"`
	Description  string `yaml:"description"`
	DefaultValue any    `yaml:"default_value"`
}

// defaultString renders a schema default or a documented default_value the way an operator
// writes it in the config file, so the two can be compared.
func defaultString(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case bool:
		if v {
			return "yes"
		}
		return "no"
	case string:
		return strings.TrimSpace(v)
	case []any, map[string]any:
		data, _ := json.Marshal(v)
		return string(data)
	default:
		return fmt.Sprint(v)
	}
}

// readMetadataOptions returns the documented options; with a tabbed form every option needs a
// group, with a flat form none may have one.
func readMetadataOptions(t testing.TB, metadataPath string, tabbed bool) []metadataOption {
	t.Helper()

	data, err := os.ReadFile(metadataPath)
	require.NoError(t, err)
	var doc struct {
		Modules []struct {
			Setup struct {
				Configuration struct {
					Options struct {
						List []metadataOption `yaml:"list"`
					} `yaml:"options"`
				} `yaml:"configuration"`
			} `yaml:"setup"`
		} `yaml:"modules"`
	}
	require.NoError(t, yaml.Unmarshal(data, &doc))
	require.NotEmptyf(t, doc.Modules, "%s describes no modules", metadataPath)

	// A collector with several documented integrations repeats the option list per module, and they
	// all share the one config_schema.json, so every module's groups must map to the same tabs.
	var options []metadataOption
	for _, module := range doc.Modules {
		options = append(options, module.Setup.Configuration.Options.List...)
	}
	require.NotEmptyf(t, options, "%s documents no config options", metadataPath)
	for _, option := range options {
		if tabbed {
			require.NotEmptyf(t, option.Group, "%s: option %q has no group", metadataPath, option.Name)
		} else {
			require.Emptyf(t, option.Group, "%s: option %q has group %q, but the form has no tabs", metadataPath, option.Name, option.Group)
		}
	}
	return options
}

// rootProperty reduces a documented option name to the top-level property a tab can list:
// "rules[].query.period" and "limits.max_instances" become "rules" and "limits".
func rootProperty(option string) string {
	if i := strings.IndexAny(option, ".["); i >= 0 {
		return option[:i]
	}
	return option
}
