// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func snmpTargetIdentity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	c := New(ddsnmp.NewDeviceStore())
	require.NoError(t, yaml.Unmarshal([]byte(config), c))
	return c.TargetIdentity()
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
	identity, err := snmpTargetIdentity(t, "hostname: 192.0.2.10\ncreate_vnode: no\ncommunity: sentinel-community\n")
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
}

// The declared node is the node the device refresh creates.
func TestCollector_TargetIdentityMatchesCreatedNode(t *testing.T) {
	for name, config := range map[string]string{
		"hostname":   "hostname: 192.0.2.10\n",
		"configured": "hostname: 192.0.2.10\nlocal_vnode:\n  guid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n",
	} {
		t.Run(name, func(t *testing.T) {
			c := New(ddsnmp.NewDeviceStore())
			require.NoError(t, yaml.Unmarshal([]byte(config), c))
			declared, err := c.TargetIdentity()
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
