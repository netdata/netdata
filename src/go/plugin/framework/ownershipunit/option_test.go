// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

// The option grammar as users write it in YAML. YAML 1.1 decodes yes/no to
// booleans, which is the only accepted form of enabled.
func TestParseOption_YAML(t *testing.T) {
	tests := map[string]struct {
		yaml       string
		want       *Option
		wantShared bool
		wantErr    string
	}{
		"not set":                  {yaml: "other: 1"},
		"null":                     {yaml: "ha:"},
		"enabled":                  {yaml: "ha: {enabled: yes}", want: &Option{Enabled: new(true)}, wantShared: true},
		"enabled true":             {yaml: "ha: {enabled: true}", want: &Option{Enabled: new(true)}, wantShared: true},
		"disabled":                 {yaml: "ha: {enabled: no}", want: &Option{Enabled: new(false)}},
		"name implies enabled":     {yaml: "ha: {name: core-router.1}", want: &Option{Name: "core-router.1"}, wantShared: true},
		"explicit no wins on name": {yaml: "ha: {enabled: no, name: r1}", want: &Option{Enabled: new(false), Name: "r1"}},
		"enabled with group": {
			yaml:       "ha: {enabled: yes, group: dc-1}",
			want:       &Option{Enabled: new(true), Group: "dc-1"},
			wantShared: true,
		},
		"all fields": {
			yaml:       "ha:\n  enabled: yes\n  name: r1\n  group: dc1\n",
			want:       &Option{Enabled: new(true), Name: "r1", Group: "dc1"},
			wantShared: true,
		},
		"scalar yes":            {yaml: "ha: yes", wantErr: "must be a mapping"},
		"scalar name":           {yaml: "ha: router1", wantErr: "must be a mapping"},
		"list":                  {yaml: "ha: [yes]", wantErr: "must be a mapping"},
		"empty mapping":         {yaml: "ha: {}", wantErr: "must set enabled or name"},
		"group alone":           {yaml: "ha: {group: dc1}", wantErr: "must set enabled or name"},
		"unknown key":           {yaml: "ha: {enabled: yes, unit: x}", wantErr: `ha: unknown key (accepted: enabled, name, group)`},
		"enabled as string":     {yaml: `ha: {enabled: "yes"}`, wantErr: "ha.enabled must be yes or no"},
		"name as number":        {yaml: "ha: {name: 1}", wantErr: "ha.name must be a string"},
		"name uppercase":        {yaml: "ha: {name: Router1}", wantErr: "ha.name must be 1 to 128"},
		"name with space":       {yaml: "ha: {name: 'a b'}", wantErr: "ha.name must be 1 to 128"},
		"name with colon":       {yaml: "ha: {name: 'a:b'}", wantErr: "ha.name must be 1 to 128"},
		"name too long":         {yaml: "ha: {name: " + strings.Repeat("a", MaxNameLen+1) + "}", wantErr: "ha.name"},
		"group invalid":         {yaml: "ha: {enabled: yes, group: DC1}", wantErr: "ha.group"},
		"empty name and no bit": {yaml: "ha: {name: ''}", wantErr: "must set enabled or name"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var m map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(test.yaml), &m))

			got, err := ParseOption(m[OptionKey])

			if test.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Equal(t, test.wantShared, got.Shared())
		})
	}
}

func TestParseOption_LongestName(t *testing.T) {
	name := strings.Repeat("a", MaxNameLen)
	got, err := ParseOption(map[string]any{"name": name})
	require.NoError(t, err)
	assert.Equal(t, &Option{Name: name}, got)
}

// Configuration created through DynCfg arrives as JSON.
func TestParseOption_JSON(t *testing.T) {
	var m map[string]any
	require.NoError(t, json.Unmarshal([]byte(`{"ha":{"enabled":true,"group":"dc1"}}`), &m))
	got, err := ParseOption(m[OptionKey])
	require.NoError(t, err)
	assert.Equal(t, &Option{Enabled: new(true), Group: "dc1"}, got)

	require.NoError(t, json.Unmarshal([]byte(`{"ha":"yes"}`), &m))
	_, err = ParseOption(m[OptionKey])
	assert.ErrorContains(t, err, "must be a mapping")
}

// Typed configuration (vnode definitions) uses the same grammar and writes
// back only what was set.
func TestOption_TypedRoundTrip(t *testing.T) {
	type holder struct {
		HA *Option `yaml:"ha,omitempty" json:"ha,omitempty"`
	}

	var h holder
	require.NoError(t, yaml.Unmarshal([]byte("ha: {enabled: no, name: r1}"), &h))
	assert.Equal(t, &Option{Enabled: new(false), Name: "r1"}, h.HA)
	out, err := yaml.Marshal(h)
	require.NoError(t, err)
	assert.Equal(t, "ha:\n  enabled: false\n  name: r1\n", string(out))

	h = holder{}
	require.NoError(t, json.Unmarshal([]byte(`{"ha":{"name":"r1","group":"dc1"}}`), &h))
	assert.Equal(t, &Option{Name: "r1", Group: "dc1"}, h.HA)
	js, err := json.Marshal(h)
	require.NoError(t, err)
	assert.JSONEq(t, `{"ha":{"name":"r1","group":"dc1"}}`, string(js))

	assert.ErrorContains(t, yaml.Unmarshal([]byte("ha: yes"), &holder{}), "must be a mapping")
	assert.ErrorContains(t, json.Unmarshal([]byte(`{"ha":{"x":1}}`), &holder{}), "unknown key")

	h = holder{}
	require.NoError(t, json.Unmarshal([]byte(`{"ha":null}`), &h))
	assert.Nil(t, h.HA)
}
