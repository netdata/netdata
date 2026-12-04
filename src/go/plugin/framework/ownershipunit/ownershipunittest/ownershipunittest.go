// SPDX-License-Identifier: GPL-3.0-or-later

// Package ownershipunittest holds test helpers for collectors that declare a
// target identity: they run a declaration with the job manager's decoder over
// a configuration written as a job file or as a DynCfg submission, and check
// that the declaration decodes only keys of the collector's configuration.
package ownershipunittest

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// Declare is a collector's TargetIdentity method value, taken from a fresh
// instance of the collector.
type Declare func(decode func(into any) error) (ownershipunit.TargetIdentity, error)

// FromYAML declares a target from a job configuration written as a job file.
func FromYAML(t *testing.T, declare Declare, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	var m map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(config), &m))
	return declare(ownershipunit.ConfigDecoder(m))
}

// FromJSON declares a target from a job configuration submitted as JSON
// through DynCfg, decoded and cloned as DynCfg does.
func FromJSON(t *testing.T, declare Declare, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	var cfg confgroup.Config
	require.NoError(t, json.Unmarshal([]byte(config), &cfg))
	cfg, err := cfg.Clone()
	require.NoError(t, err)
	return declare(ownershipunit.ConfigDecoder(cfg))
}

// AssertDecodedKeys asserts that every key the declaration decodes is a key
// of the collector's configuration type, so a renamed option cannot silently
// leave the identity on its default. config is a value of that type.
func AssertDecodedKeys(t *testing.T, declare Declare, config any) {
	t.Helper()
	var decoded []string
	_, _ = declare(func(into any) error {
		decoded = append(decoded, yamlKeys(reflect.TypeOf(into), "", false)...)
		return nil
	})
	require.NotEmpty(t, decoded, "the declaration decodes no key")

	known := yamlKeys(reflect.TypeOf(config), "", true)
	for _, key := range decoded {
		require.Truef(t, slices.Contains(known, key), "decoded key %q is not a configuration key", key)
	}
}

var yamlUnmarshaler = reflect.TypeFor[yaml.Unmarshaler]()

// yamlKeys returns the dotted YAML key paths of a type as yaml.v2 decodes it:
// leaf paths only, or every path when all is set.
func yamlKeys(typ reflect.Type, prefix string, all bool) []string {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	// A nested type with its own decoder is a leaf; the configuration type
	// itself is walked, as custom decoders of collector configurations decode
	// into a type with the same fields.
	if typ.Kind() != reflect.Struct || (prefix != "" && reflect.PointerTo(typ).Implements(yamlUnmarshaler)) {
		if prefix == "" {
			return nil
		}
		return []string{prefix}
	}
	var keys []string
	for field := range typ.Fields() {
		if !field.IsExported() && !field.Anonymous {
			continue
		}
		name, options, _ := strings.Cut(field.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if slices.Contains(strings.Split(options, ","), "inline") {
			keys = append(keys, yamlKeys(field.Type, prefix, all)...)
			continue
		}
		if name == "" {
			name = strings.ToLower(field.Name)
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		nested := yamlKeys(field.Type, path, all)
		if all && (len(nested) != 1 || nested[0] != path) {
			keys = append(keys, path)
		}
		keys = append(keys, nested...)
	}
	return keys
}
