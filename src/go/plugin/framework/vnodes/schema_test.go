// SPDX-License-Identifier: GPL-3.0-or-later

package vnodes

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/snmpauth"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVnodeSchemaModesAndCredentials(t *testing.T) {
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(ConfigSchemaFor(true)), &doc))
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("vnode.json", doc["jsonSchema"]))
	schema, err := compiler.Compile("vnode.json")
	require.NoError(t, err)
	t.Run("authored get roundtrip", func(t *testing.T) {
		config := Config{VirtualNode: VirtualNode{Name: "router"}, Mode: "snmp", ModeSNMP: &SNMPConfig{
			Address: "device", Timeout: confopt.Duration(5 * time.Second),
			Config: snmpauth.Config{Version: "2c", Credentials: &snmpauth.Community{Community: "fixture"}},
		}}
		raw, err := json.Marshal(config)
		require.NoError(t, err)
		var form any
		require.NoError(t, json.Unmarshal(raw, &form))
		require.NoError(t, schema.Validate(form), "authored get must be editable in its schema")
	})
	for _, level := range []string{"authNoPriv", "authPriv"} {
		t.Run("multibyte password/"+level, func(t *testing.T) {
			c := Config{VirtualNode: VirtualNode{Name: "router", SourceType: "user"}, Mode: "snmp", ModeSNMP: &SNMPConfig{
				Address: "device",
				Config:  snmpauth.Config{Version: "3", Credentials3: &snmpauth.USM{Username: "fixture", SecurityLevel: level, AuthPassword: "éééé", PrivPassword: "éééé"}},
			}}
			c.NormalizeCredentials()
			require.NoError(t, c.Validate())
			raw, err := json.Marshal(c)
			require.NoError(t, err)
			var form any
			require.NoError(t, json.Unmarshal(raw, &form))
			require.NoError(t, schema.Validate(form), "valid byte-length passwords must remain editable")
		})
	}
	for _, tc := range []struct {
		config string
		valid  bool
	}{
		{`{"guid":"6e17cd2c-0518-4e94-965b-d25673decb21"}`, true},
		{`{}`, false},
		{`{"mode":"static"}`, false},
		{`{"mode":"snmp","mode_snmp":{"address":"device","version":"2c","credentials":{"community":"fixture"}}}`, true},
		{`{"mode":"snmp","mode_snmp":{"address":"device","version":"3","credentials3":{"username":"fixture","security_level":"noAuthNoPriv"}}}`, true},
		{`{"mode":"snmp","mode_snmp":{"address":"device","version":"3","credentials3":{"username":"fixture","security_level":"authPriv"}}}`, false},
		{`{"mode":"snmp","mode_snmp":{"address":"device","version":"2c"}}`, false},
		{`{"mode":"snmp"}`, false},
	} {
		var config any
		require.NoError(t, json.Unmarshal([]byte(tc.config), &config))
		if tc.valid {
			require.NoError(t, schema.Validate(config), tc.config)
		} else {
			require.Error(t, schema.Validate(config), tc.config)
		}
	}
	static := ConfigSchemaFor(false)
	require.NotContains(t, static, "mode_snmp")
	require.NotContains(t, static, "credentials")
	require.NotContains(t, static, "SNMP")
}

func TestVnodeSchemaHA(t *testing.T) {
	const guid = `"guid":"6e17cd2c-0518-4e94-965b-d25673decb21"`
	tests := map[string]struct {
		ha         string // the "ha" member and any other members after guid
		formAccept bool
	}{
		"no ha":                           {ha: ``, formAccept: true},
		"ha null":                         {ha: `,"ha":null`, formAccept: true},
		"enabled with stale_after":        {ha: `,"stale_after":60,"ha":{"enabled":true}`, formAccept: true},
		"enabled, name and group":         {ha: `,"stale_after":60,"ha":{"enabled":true,"name":"core-router","group":"dc1"}`, formAccept: true},
		"disabled without stale_after":    {ha: `,"ha":{"enabled":false,"name":"core-router"}`, formAccept: true},
		"enabled without stale_after":     {ha: `,"ha":{"enabled":true}`},
		"enabled with zero stale_after":   {ha: `,"stale_after":0,"ha":{"enabled":true}`},
		"enabled with null stale_after":   {ha: `,"stale_after":null,"ha":{"enabled":true}`},
		"empty mapping":                   {ha: `,"ha":{}`},
		"group only":                      {ha: `,"ha":{"group":"dc1"}`},
		"name only, stricter than plugin": {ha: `,"stale_after":60,"ha":{"name":"core-router"}`},
		"invalid name":                    {ha: `,"stale_after":60,"ha":{"enabled":true,"name":"Core Router"}`},
		"invalid group":                   {ha: `,"stale_after":60,"ha":{"enabled":true,"group":"DC1"}`},
	}
	for _, snmp := range []bool{true, false} {
		var doc map[string]any
		require.NoError(t, json.Unmarshal([]byte(ConfigSchemaFor(snmp)), &doc))
		compiler := jsonschema.NewCompiler()
		require.NoError(t, compiler.AddResource("vnode.json", doc["jsonSchema"]))
		schema, err := compiler.Compile("vnode.json")
		require.NoError(t, err)

		for name, test := range tests {
			t.Run(fmt.Sprintf("snmp=%v/%s", snmp, name), func(t *testing.T) {
				raw := `{` + guid + test.ha + `}`
				var form any
				require.NoError(t, json.Unmarshal([]byte(raw), &form))
				formErr := schema.Validate(form)
				if !test.formAccept {
					require.Error(t, formErr, "the form must refuse %s", raw)
					return
				}
				require.NoError(t, formErr)

				// The form must never offer what the plugin rejects.
				var c Config
				require.NoError(t, json.Unmarshal([]byte(raw), &c))
				c.Name, c.Hostname, c.SourceType = "router", "router", "user"
				require.NoError(t, c.Validate())

				// A shared vnode read back through DynCfg stays editable.
				back, err := json.Marshal(c)
				require.NoError(t, err)
				var got any
				require.NoError(t, json.Unmarshal(back, &got))
				require.NoError(t, schema.Validate(got), "read back as %s", back)
				assert.Equal(t, form.(map[string]any)["ha"], got.(map[string]any)["ha"], "ha read back as %s", back)
			})
		}
	}
}
