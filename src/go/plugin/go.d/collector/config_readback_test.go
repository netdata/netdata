// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// configReadBackGaps are known violations of the read-back rule below, kept visible until each is
// fixed in its collector. An entry that starts passing fails the test, so the fix removes it here.
var configReadBackGaps = map[string][]string{
	"fluentd":   {"permit_plugin"},
	"mssql":     {"autodetection_retry"},
	"pihole":    {"setup_vars_path"},
	"ping":      {"autodetection_retry"},
	"wireguard": {"autodetection_retry"},
}

// TestConfigSchemaPropertiesSurviveConfigurationReadBack is a rule over every registered go.d
// collector. DynCfg applies a job's YAML to a fresh collector and sends json.Marshal of its
// Configuration() to the form (src/go/plugin/agent/jobmgr/joboutput/config_factory.go). A top-level
// form property the config struct does not hold is dropped there: the form opens without the value
// and saving the job removes it. A failure is fixed in the collector's config struct, never here.
func TestConfigSchemaPropertiesSurviveConfigurationReadBack(t *testing.T) {
	registry, _ := NewRegistry(t.TempDir())

	for _, module := range slices.Sorted(maps.Keys(registry)) {
		creator := registry[module]
		if creator.JobConfigSchema == "" {
			continue
		}
		var doc map[string]any
		require.NoErrorf(t, json.Unmarshal([]byte(creator.JobConfigSchema), &doc), "%s: config schema", module)
		resolver := collecttest.NewSchemaResolver(mapField(doc["jsonSchema"]))

		for _, property := range slices.Sorted(maps.Keys(resolver.Properties(resolver.Root()))) {
			problem := configReadBackProblem(t, module, creator, property)
			if slices.Contains(configReadBackGaps[module], property) {
				assert.NotEmptyf(t, problem,
					"%s: schema property %q now survives read-back; remove it from configReadBackGaps", module, property)
				continue
			}
			assert.Emptyf(t, problem, "%s: schema property %q %s", module, property, problem)
		}
	}
}

// configReadBackProblem gives the property a value on a fresh collector, the way DynCfg applies a
// job, and reports why it does not come back from Configuration(), or "" when it does.
func configReadBackProblem(t *testing.T, module string, creator collectorapi.Creator, property string) string {
	t.Helper()
	collector := newConfigModule(t, module, creator)

	field, ok := yamlField(reflect.ValueOf(collector), property)
	if !ok {
		return "has no settable YAML field on the collector; a value saved in the form is not applied"
	}
	setNonZero(field)

	payload, err := json.Marshal(collector.Configuration())
	require.NoErrorf(t, err, "%s: marshaling Configuration()", module)
	var readBack map[string]json.RawMessage
	require.NoErrorf(t, json.Unmarshal(payload, &readBack), "%s: Configuration() is not a JSON object", module)
	if _, ok := readBack[property]; !ok {
		return "is missing from Configuration(); the form opens without it and saving the job drops it"
	}
	return ""
}

type configModule interface {
	Configuration() any
}

func newConfigModule(t *testing.T, module string, creator collectorapi.Creator) configModule {
	t.Helper()
	switch {
	case creator.CreateV2 != nil:
		return creator.CreateV2()
	case creator.Create != nil:
		return creator.Create()
	default:
		require.Failf(t, "no collector constructor", "%s: creator has neither Create nor CreateV2", module)
		return nil
	}
}

// yamlField finds the field yaml.v2 decodes key into, following the decoder's rules: an explicit tag
// name, else the lowercased Go name; ",inline" structs are flattened; embedded fields are not inlined
// without the tag; unexported fields are skipped.
func yamlField(value reflect.Value, key string) (reflect.Value, bool) {
	for value.Kind() == reflect.Pointer {
		if value.IsNil() {
			if !value.CanSet() {
				return reflect.Value{}, false
			}
			value.Set(reflect.New(value.Type().Elem()))
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return reflect.Value{}, false
	}
	for i := range value.NumField() {
		structField := value.Type().Field(i)
		if !structField.IsExported() && !structField.Anonymous {
			continue
		}
		name, options, _ := strings.Cut(structField.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if slices.Contains(strings.Split(options, ","), "inline") {
			if field, ok := yamlField(value.Field(i), key); ok {
				return field, true
			}
			continue
		}
		if name == "" {
			name = strings.ToLower(structField.Name)
		}
		if name == key && value.Field(i).CanSet() {
			return value.Field(i), true
		}
	}
	return reflect.Value{}, false
}

// setNonZero gives a field a value encoding/json does not drop under omitempty, so the read-back
// check sees the key whenever the config struct carries it.
func setNonZero(field reflect.Value) {
	switch field.Kind() {
	case reflect.String:
		field.SetString("x")
	case reflect.Bool:
		field.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		field.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		field.SetUint(1)
	case reflect.Float32, reflect.Float64:
		field.SetFloat(1)
	case reflect.Pointer:
		field.Set(reflect.New(field.Type().Elem()))
		setNonZero(field.Elem())
	case reflect.Slice:
		field.Set(reflect.MakeSlice(field.Type(), 1, 1))
	case reflect.Map:
		field.Set(reflect.MakeMap(field.Type()))
		field.SetMapIndex(reflect.Zero(field.Type().Key()), reflect.Zero(field.Type().Elem()))
	case reflect.Interface:
		if field.Type().NumMethod() == 0 {
			field.Set(reflect.ValueOf("x"))
		}
	default:
		// Structs and arrays are never omitted by omitempty.
	}
}
