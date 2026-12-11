// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func snmpTargetIdentity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	return ownershipunittest.FromYAML(t, New(ddsnmp.NewDeviceStore()).TargetIdentity, config)
}

func TestCollector_TargetIdentity(t *testing.T) {
	tests := map[string]struct {
		config  string
		want    ownershipunit.TargetIdentity
		wantErr bool
	}{
		"created vnode: GUID from the hostname": {
			config: "hostname: 192.0.2.10\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "a17ae22f-d7f5-50b2-bdb1-ecfd0d321ed6"},
		},
		"created vnode: configured GUID": {
			config: "hostname: 192.0.2.10\nlocal_vnode:\n  guid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
		},
		"no vnode: address and default port": {
			config: "hostname: ' 192.0.2.10 '\ncreate_vnode: no\n",
			want:   ownershipunit.TargetIdentity{Input: map[string]string{"address": "192.0.2.10", "port": "161"}},
		},
		"legacy inline vnode object: its GUID": {
			config: "hostname: 192.0.2.10\nvnode:\n  guid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n  hostname: router\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
		},
		"legacy inline vnode object with an empty GUID: GUID from the hostname": {
			config: "hostname: 192.0.2.10\nvnode:\n  hostname: router\n  guid:\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "a17ae22f-d7f5-50b2-bdb1-ecfd0d321ed6"},
		},
		"legacy inline vnode object without a GUID: GUID from the hostname": {
			config: "hostname: 192.0.2.10\nvnode:\n  hostname: router\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "a17ae22f-d7f5-50b2-bdb1-ecfd0d321ed6"},
		},
		"configured vnode reference: address and port": {
			config: "hostname: router.example\nvnode: router\noptions:\n  port: 1161\n",
			want:   ownershipunit.TargetIdentity{Input: map[string]string{"address": "router.example", "port": "1161"}},
		},
		"secret reference as written": {
			config: "hostname: ${env:ROUTER_ADDRESS}\ncreate_vnode: no\n",
			want: ownershipunit.TargetIdentity{
				Input: map[string]string{"address": "${env:ROUTER_ADDRESS}", "port": "161"},
			},
		},
		"secret reference in the port, as written": {
			config: "hostname: 192.0.2.10\ncreate_vnode: no\noptions:\n  port: ${env:ROUTER_PORT}\n",
			want: ownershipunit.TargetIdentity{
				Input: map[string]string{"address": "192.0.2.10", "port": "${env:ROUTER_PORT}"},
			},
		},
		// The node is known only once the reference resolves, after the job
		// starts: the device address and port identify the job.
		"created vnode with a GUID reference: address and port": {
			config: "hostname: 192.0.2.10\nlocal_vnode:\n  guid: ${store:vault:routers:guid}\n",
			want:   ownershipunit.TargetIdentity{Input: map[string]string{"address": "192.0.2.10", "port": "161"}},
		},
		"create_vnode as a reference: address and port": {
			config: "hostname: 192.0.2.10\ncreate_vnode: ${env:CREATE_VNODE}\n",
			want:   ownershipunit.TargetIdentity{Input: map[string]string{"address": "192.0.2.10", "port": "161"}},
		},
		"typed fields that do not identify the device are not decoded": {
			config: "hostname: 192.0.2.10\ncreate_vnode: no\nupdate_every: ${env:EVERY}\nlocal_vnode:\n  stale_after: ${env:STALE}\n",
			want:   ownershipunit.TargetIdentity{Input: map[string]string{"address": "192.0.2.10", "port": "161"}},
		},
		"created vnode: GUID from a host name": {
			config: "hostname: router.example\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "f4fbde8e-4ca8-5f1b-818e-a750b6b61fb2"},
		},
		// A hostname reference names the node only once it resolves, after
		// the job starts: the address and port identify the job.
		"created vnode with a hostname reference: address and port": {
			config: "hostname: ${env:ROUTER_ADDRESS}\n",
			want: ownershipunit.TargetIdentity{
				Input: map[string]string{"address": "${env:ROUTER_ADDRESS}", "port": "161"},
			},
		},
		"legacy inline vnode object with a hostname reference: address and port": {
			config: "hostname: ${store:vault:routers:address}\nvnode:\n  hostname: router\n",
			want: ownershipunit.TargetIdentity{
				Input: map[string]string{"address": "${store:vault:routers:address}", "port": "161"},
			},
		},
		"created vnode with a hostname reference and a configured GUID: the GUID": {
			config: "hostname: ${env:ROUTER_ADDRESS}\nlocal_vnode:\n  guid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n",
			want:   ownershipunit.TargetIdentity{NodeGUID: "3f2504e0-4f89-11d3-9a0c-0305e82c3301"},
		},
		"no hostname": {
			config:  "community: public\n",
			wantErr: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := snmpTargetIdentity(t, test.config)

			if test.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// A shared job whose created device vnode would have no stale period is
// refused; the rule leaves every other job alone.
func TestCollector_TargetIdentityRejectsDeviceVnodeWithoutStalePeriod(t *testing.T) {
	const device = "hostname: 192.0.2.10\nupdate_every: 10\n"
	const deviceJSON = `{"hostname":"192.0.2.10","update_every":10,`
	tests := map[string]struct {
		config       string
		json         bool
		wantRejected bool
	}{
		"default threshold":  {config: device},
		"threshold 1":        {config: device + "vnode_device_down_threshold: 1\n"},
		"threshold 0":        {config: device + "vnode_device_down_threshold: 0\n", wantRejected: true},
		"negative threshold": {config: device + "vnode_device_down_threshold: -1\n", wantRejected: true},
		"threshold 0, legacy vnode": {
			config:       device + "vnode_device_down_threshold: 0\nvnode:\n  hostname: router\n",
			wantRejected: true,
		},
		"threshold 0, no hostname": {
			config:       "update_every: 10\nvnode_device_down_threshold: 0\n",
			wantRejected: true,
		},
		"threshold 0, no update_every": {
			config:       "hostname: 192.0.2.10\nvnode_device_down_threshold: 0\n",
			wantRejected: true,
		},
		"threshold 0, update_every as a reference": {
			config:       "hostname: 192.0.2.10\nupdate_every: ${env:EVERY}\nvnode_device_down_threshold: 0\n",
			wantRejected: true,
		},
		// The option decodes into an int: 0.0 and 0.5 are 0, 1.5 is 1.
		"threshold 0.0":          {config: device + "vnode_device_down_threshold: 0.0\n", wantRejected: true},
		"threshold 0.5":          {config: device + "vnode_device_down_threshold: 0.5\n", wantRejected: true},
		"threshold 1.5":          {config: device + "vnode_device_down_threshold: 1.5\n"},
		"threshold 0 as JSON":    {config: deviceJSON + `"vnode_device_down_threshold":0}`, json: true, wantRejected: true},
		"threshold 0.0 as JSON":  {config: deviceJSON + `"vnode_device_down_threshold":0.0}`, json: true, wantRejected: true},
		"threshold 0.5 as JSON":  {config: deviceJSON + `"vnode_device_down_threshold":0.5}`, json: true, wantRejected: true},
		"default threshold JSON": {config: deviceJSON + `"create_vnode":true}`, json: true},
		// A quoted number fails the collector's own decoding when the job
		// starts; it is not a number as written.
		"threshold quoted":         {config: device + "vnode_device_down_threshold: '0'\n"},
		"threshold 0, named vnode": {config: device + "vnode_device_down_threshold: 0\nvnode: router\n"},
		"threshold 0, no vnode":    {config: device + "vnode_device_down_threshold: 0\ncreate_vnode: no\n"},
		"threshold as a reference": {config: device + "vnode_device_down_threshold: ${env:THRESHOLD}\n"},
		"create_vnode as a reference": {
			config: device + "vnode_device_down_threshold: 0\ncreate_vnode: ${env:CREATE}\n",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			declare := New(ddsnmp.NewDeviceStore()).TargetIdentity
			var err error
			if test.json {
				_, err = ownershipunittest.FromJSON(t, declare, test.config)
			} else {
				_, err = ownershipunittest.FromYAML(t, declare, test.config)
			}

			if !test.wantRejected {
				require.NoError(t, err)
				return
			}
			rejection, ok := errors.AsType[*ownershipunit.ConfigRejection](err)
			require.True(t, ok, "not a configuration rejection: %v", err)
			assert.Equal(t,
				"vnode_device_down_threshold must be at least 1 when ha is enabled: "+
					"the device vnode needs a stale period to go offline on a member that stops collecting it",
				rejection.Error())
		})
	}
}

// Credentials, profiles and protocol options do not identify the device;
// the address, port and created node do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	const base = "hostname: 192.0.2.10\ncreate_vnode: no\n"
	baseline, err := snmpTargetIdentity(t, base)
	require.NoError(t, err)

	same := map[string]string{
		"community":     base + "community: private-community\n",
		"snmpv3 user":   base + "user:\n  name: monitor\n  level: authPriv\n  auth_key: auth-secret\n  priv_key: priv-secret\n",
		"options":       base + "options:\n  version: '3'\n  timeout: 10\n  retries: 5\n  max_request_size: 20\n",
		"profiles":      base + "manual_profiles: [cisco]\n",
		"update every":  base + "update_every: 30\n",
		"ping settings": base + "ping:\n  enabled: no\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := snmpTargetIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	different := map[string]string{
		"address":         "hostname: 192.0.2.11\ncreate_vnode: no\n",
		"port":            base + "options:\n  port: 1161\n",
		"creates a vnode": "hostname: 192.0.2.10\n",
	}
	for name, config := range different {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := snmpTargetIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// The identity of a job is equal on every Agent and never shows a
// configured value in clear.
func TestCollector_TargetIdentityUnit(t *testing.T) {
	tests := map[string]string{
		"no vnode":                          "hostname: 192.0.2.10\ncreate_vnode: no\ncommunity: sentinel-community\n",
		"created vnode GUID as a reference": "hostname: 192.0.2.10\ncommunity: sentinel-community\nlocal_vnode:\n  guid: ${env:sentinel}\n",
	}
	for name, config := range tests {
		t.Run(name, func(t *testing.T) {
			identity, err := snmpTargetIdentity(t, config)
			require.NoError(t, err)
			unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
				Plugin: "go.d",
				Module: "snmp",
				Name:   "core",
				Option: &ownershipunit.Option{Enabled: new(true)},
			}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
			require.NoError(t, err)
			require.True(t, shared)

			assert.Equal(t, "target:go.d:snmp:6bbc93e339e29bdd80caafeb1325d498", unit.ID)
			assert.NotContains(t, unit.ID, "192.0.2.10")
			assert.NotContains(t, unit.ID, "sentinel")
		})
	}
}

// The declared node is the node the device refresh creates.
func TestCollector_TargetIdentityMatchesCreatedNode(t *testing.T) {
	for name, config := range map[string]string{
		"hostname":          "hostname: 192.0.2.10\n",
		"host name":         "hostname: router.example\n",
		"configured":        "hostname: 192.0.2.10\nlocal_vnode:\n  guid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n",
		"legacy":            "hostname: 192.0.2.10\nvnode:\n  guid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n",
		"legacy empty GUID": "hostname: 192.0.2.10\nvnode:\n  hostname: router\n  guid:\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := New(ddsnmp.NewDeviceStore())
			require.NoError(t, yaml.Unmarshal([]byte(config), c))
			declared, err := snmpTargetIdentity(t, config)
			require.NoError(t, err)

			created, err := ddsnmp.ComposeDeviceIdentity(&snmputils.SysInfo{Name: "router"}, nil, ddsnmp.DeviceIdentityOptions{
				Address: c.Hostname,
				GUID:    c.LocalVnode.GUID,
			})
			require.NoError(t, err)
			assert.Equal(t, created.GUID, declared.NodeGUID)
		})
	}
}

// The declaration decodes only keys of the collector's configuration.
func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New(ddsnmp.NewDeviceStore()).TargetIdentity, Config{})
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target: a port written as a number, as a quoted number, as a JSON number or
// left at its default is one port.
func TestCollector_TargetIdentitySources(t *testing.T) {
	declare := New(ddsnmp.NewDeviceStore()).TargetIdentity
	baseline, err := snmpTargetIdentity(t, "hostname: 192.0.2.10\ncreate_vnode: no\n")
	require.NoError(t, err)

	sources := map[string]func(t *testing.T) (ownershipunit.TargetIdentity, error){
		"YAML number": func(t *testing.T) (ownershipunit.TargetIdentity, error) {
			return snmpTargetIdentity(t, "hostname: 192.0.2.10\ncreate_vnode: no\noptions:\n  port: 161\n")
		},
		"YAML quoted number": func(t *testing.T) (ownershipunit.TargetIdentity, error) {
			return snmpTargetIdentity(t, "hostname: 192.0.2.10\ncreate_vnode: no\noptions:\n  port: '161'\n")
		},
		"JSON number": func(t *testing.T) (ownershipunit.TargetIdentity, error) {
			return ownershipunittest.FromJSON(t, declare,
				`{"hostname": "192.0.2.10", "create_vnode": false, "options": {"port": 161, "timeout": 5}}`)
		},
	}
	for name, source := range sources {
		t.Run(name, func(t *testing.T) {
			got, err := source(t)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	t.Run("JSON legacy vnode with a null GUID", func(t *testing.T) {
		fromYAML, err := snmpTargetIdentity(t, "hostname: 192.0.2.10\n")
		require.NoError(t, err)
		fromJSON, err := ownershipunittest.FromJSON(t, declare,
			`{"hostname": "192.0.2.10", "vnode": {"hostname": "router", "guid": null}}`)
		require.NoError(t, err)
		assert.Equal(t, fromYAML, fromJSON)
	})

	t.Run("JSON created vnode", func(t *testing.T) {
		fromYAML, err := snmpTargetIdentity(t, "hostname: 192.0.2.10\n")
		require.NoError(t, err)
		fromJSON, err := ownershipunittest.FromJSON(t, declare, `{"hostname": "192.0.2.10", "create_vnode": true}`)
		require.NoError(t, err)
		assert.Equal(t, fromYAML, fromJSON)
	})
}
