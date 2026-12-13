// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestJobForm(t *testing.T) {
	section := JobForm()
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("job.json", map[string]any{
		"type": "object",
		"properties": map[string]any{
			"vnode":   map[string]any{"type": "string"},
			OptionKey: section.Property,
		},
		"allOf": []any{section.VnodeRule},
	}))
	schema, err := compiler.Compile("job.json")
	require.NoError(t, err)

	tests := map[string]struct {
		job        string
		formAccept bool
		pluginOK   bool // ParseOption accepts the ha value; checked only when the form accepts it
	}{
		"no ha":                   {job: `{}`, formAccept: true},
		"ha null":                 {job: `{"ha":null}`, formAccept: true},
		"enabled":                 {job: `{"ha":{"enabled":true}}`, formAccept: true, pluginOK: true},
		"disabled":                {job: `{"ha":{"enabled":false}}`, formAccept: true, pluginOK: true},
		"enabled, name and group": {job: `{"ha":{"enabled":true,"name":"db-primary","group":"dc1"}}`, formAccept: true, pluginOK: true},
		"empty vnode with ha":     {job: `{"vnode":"","ha":{"enabled":true}}`, formAccept: true, pluginOK: true},
		"vnode without ha":        {job: `{"vnode":"router"}`, formAccept: true},
		"vnode with ha null":      {job: `{"vnode":"router","ha":null}`, formAccept: true},
		"vnode with ha":           {job: `{"vnode":"router","ha":{"enabled":true}}`},
		"empty mapping":           {job: `{"ha":{}}`},
		"group only":              {job: `{"ha":{"group":"dc1"}}`},
		"name only, stricter":     {job: `{"ha":{"name":"db-primary"}}`},
		"unknown key":             {job: `{"ha":{"enabled":true,"mode":"x"}}`, formAccept: true}, // the plugin refuses it on save
		"invalid name":            {job: `{"ha":{"enabled":true,"name":"DB Primary"}}`},
		"name too long":           {job: `{"ha":{"enabled":true,"name":"` + strings.Repeat("a", MaxNameLen+1) + `"}}`},
		"invalid group":           {job: `{"ha":{"enabled":true,"group":"DC1"}}`},
		"not a mapping":           {job: `{"ha":"yes"}`},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var job map[string]any
			require.NoError(t, json.Unmarshal([]byte(test.job), &job))
			formErr := schema.Validate(job)
			if !test.formAccept {
				require.Error(t, formErr, "the form must refuse %s", test.job)
				return
			}
			require.NoError(t, formErr)

			opt, err := ParseOption(job[OptionKey])
			if !test.pluginOK {
				if job[OptionKey] != nil {
					require.Error(t, err)
				}
				return
			}
			require.NoError(t, err, "the form must not offer what the plugin rejects")
			require.NotNil(t, opt)

			// DynCfg get returns the job's ha as written; the form opens it again.
			back, err := json.Marshal(job)
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(back, &got))
			require.NoError(t, schema.Validate(got), "read back as %s", back)
			assert.Equal(t, job[OptionKey], got[OptionKey])
		})
	}
}
