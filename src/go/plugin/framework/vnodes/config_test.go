// SPDX-License-Identifier: GPL-3.0-or-later

package vnodes

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/netdata/netdata/go/plugins/pkg/snmpauth"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestAuthoredConfigRoundtripAndResolution(t *testing.T) {
	var c Config
	require.NoError(t, yaml.Unmarshal([]byte(`name: router
mode: snmp
labels:
  site: configured
mode_snmp:
  address: router.example
  credentials:
    community: test-secret
  retries: 0
`), &c))
	c.SourceType = "stock"
	require.NoError(t, c.Validate())
	require.Nil(t, c.Resolve(nil))
	defaults := c.ModeSNMP.Defaults()
	require.Equal(t, 161, defaults.Port)
	require.Equal(t, 5*time.Second, defaults.Timeout.Duration())
	require.Equal(t, 0, *defaults.Retries)
	for _, format := range []string{"json", "yaml"} {
		t.Run(format, func(t *testing.T) {
			var raw []byte
			var err error
			var decoded Config
			if format == "json" {
				raw, err = json.Marshal(c)
				require.NoError(t, err)
				err = json.Unmarshal(raw, &decoded)
			} else {
				raw, err = yaml.Marshal(c)
				require.NoError(t, err)
				err = yaml.Unmarshal(raw, &decoded)
			}
			require.NoError(t, err)
			decoded.SourceType = c.SourceType
			require.Equal(t, c, decoded)
		})
	}
	meta := &Metadata{Hostname: "device-name", Labels: map[string]string{"site": "acquired", "model": "router"}}
	resolved := c.Resolve(meta)
	require.Equal(t, "device-name", resolved.Hostname)
	require.Equal(t, "configured", resolved.Labels["site"])
	require.Equal(t, uuid.NewSHA1(uuid.NameSpaceDNS, []byte("router.example")).String(), resolved.GUID)
	raw, err := json.Marshal(resolved)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret")
	require.NotContains(t, string(raw), "mode_snmp")
	copy := c.Copy()
	delete(copy.Labels, "site")
	require.Equal(t, "acquired", copy.Resolve(meta).Labels["site"])
	copy.Hostname = "override"
	require.Equal(t, "override", copy.Resolve(meta).Hostname)
	require.Equal(t, "router", c.Resolve(&Metadata{}).Hostname)
	require.Equal(t, "acquired", meta.Labels["site"])
}
func TestModeAwareUpdate(t *testing.T) {
	var c Config
	require.NoError(t, json.Unmarshal([]byte(`{"name":"router","mode":"snmp","mode_snmp":{"address":"router","credentials":{"community":"old"}}}`), &c))
	c.SourceType = "stock"
	require.NoError(t, c.Validate())
	next := c.Copy()
	next.Labels = map[string]string{"site": "new"}
	require.NoError(t, c.ValidateUpdate(next))
	require.True(t, c.SameAcquisition(next))
	next.ModeSNMP.Credentials3 = &snmpauth.USM{Username: "inactive"}
	require.True(t, c.SameAcquisition(next), "inactive credentials must not restart acquisition")
	next.ModeSNMP.Credentials.Community = "new"
	require.NoError(t, c.ValidateUpdate(next))
	require.False(t, c.SameAcquisition(next))
	next.ModeSNMP.Address = "replacement"
	require.Error(t, c.ValidateUpdate(next))
	next = c.Copy()
	next.GUID = uuid.NewString()
	require.Error(t, c.ValidateUpdate(next))
	next = &Config{VirtualNode: VirtualNode{Name: "router", Hostname: "router", GUID: uuid.NewString()}}
	require.Error(t, c.ValidateUpdate(next))
	require.Error(t, next.ValidateUpdate(&c))
}

func TestFileLoadDiscardsInactiveCredentials(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "vnodes.yaml"), []byte(`- name: router
  mode: snmp
  mode_snmp:
    address: device
    version: "3"
    credentials:
      community: inactive-community
    credentials3:
      username: fixture
      security_level: noAuthNoPriv
      auth_password: inactive-auth
      priv_password: inactive-priv
`), 0600))
	loaded := Load(dir, true)
	require.Contains(t, loaded, "router")
	raw, err := json.Marshal(loaded["router"])
	require.NoError(t, err)
	require.NotContains(t, string(raw), "inactive")
	require.NoError(t, loaded["router"].Validate())
}
func TestSNMPNameRequired(t *testing.T) {
	var c Config
	require.NoError(t, yaml.Unmarshal([]byte("mode: snmp\nmode_snmp:\n  address: router\n  credentials:\n    community: secret\n"), &c))
	require.ErrorContains(t, c.Validate(), "name is required")
}

func TestResolveUsesEffectiveHostnameForFallbackAndLabel(t *testing.T) {
	var c Config
	require.NoError(t, json.Unmarshal([]byte(`{"name":"stable-name","mode":"snmp","mode_snmp":{"address":"device","credentials":{"community":"fixture"}}}`), &c))
	c.SourceType = "user"
	require.NoError(t, c.Validate())
	t.Run("fallback", func(t *testing.T) {
		fallback := c.Resolve(&Metadata{Hostname: "   ", Labels: map[string]string{"description": "usable"}})
		require.Equal(t, "stable-name", fallback.Hostname)
		require.NoError(t, ValidateConfigured(fallback))
	})
	t.Run("override", func(t *testing.T) {
		c.Hostname = "override"
		effective := c.Resolve(&Metadata{Hostname: "device-name"})
		require.Equal(t, "override", effective.Hostname)
		require.Equal(t, "override", effective.Labels["_hostname"])
	})
}

func TestConfigHA(t *testing.T) {
	tests := map[string]struct {
		yaml    string
		want    *ownershipunit.Option
		wantErr string
	}{
		"not set": {
			yaml: "name: router\nhostname: router\nguid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n",
		},
		"shared": {
			yaml: "name: router\nhostname: router\nguid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\nstale_after: 60s\nha:\n  enabled: yes\n  group: dc1\n",
			want: &ownershipunit.Option{Enabled: new(true), Group: "dc1"},
		},
		"manual name": {
			yaml: "name: router\nhostname: router\nguid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\nstale_after: 60s\nha:\n  name: core-router\n",
			want: &ownershipunit.Option{Name: "core-router"},
		},
		"invalid group": {
			yaml:    "name: router\nhostname: router\nguid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\nha:\n  enabled: yes\n  group: DC1\n",
			wantErr: "ha.group",
		},
		"group only": {
			yaml:    "name: router\nhostname: router\nguid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\nha:\n  group: dc1\n",
			wantErr: "ha must set enabled or name",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var c Config
			err := yaml.Unmarshal([]byte(test.yaml), &c)
			if err == nil {
				c.SourceType = "user"
				err = c.Validate()
			}

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, c.HA)
		})
	}
}

func TestConfigHARequiresStaleAfter(t *testing.T) {
	const wantErr = "stale_after is required when ha is enabled: " +
		"set it longer than the slowest update_every of the jobs on this vnode"
	const static = "name: router\nhostname: router\nguid: 3f2504e0-4f89-11d3-9a0c-0305e82c3301\n"
	const snmp = "name: router\nmode: snmp\nmode_snmp:\n  address: router\n  credentials:\n    community: fixture\n"
	tests := map[string]struct {
		yaml    string
		ha      *ownershipunit.Option // set after decoding, which rejects an invalid option itself
		wantErr string
	}{
		"static, ha enabled, no stale_after": {
			yaml:    static + "ha:\n  enabled: yes\n",
			wantErr: wantErr,
		},
		"static, ha enabled, zero stale_after": {
			yaml:    static + "stale_after: 0s\nha:\n  enabled: yes\n",
			wantErr: wantErr,
		},
		"static, ha enabled, stale_after set": {
			yaml: static + "stale_after: 60s\nha:\n  enabled: yes\n",
		},
		"static, ha by name only, no stale_after": {
			yaml:    static + "ha:\n  name: core-router\n",
			wantErr: wantErr,
		},
		"static, ha disabled with a name, no stale_after": {
			yaml: static + "ha:\n  enabled: no\n  name: core-router\n",
		},
		"static, no ha, no stale_after": {
			yaml: static,
		},
		"static, invalid ha wins": {
			yaml:    static,
			ha:      &ownershipunit.Option{Group: "dc1"},
			wantErr: "ha must set enabled or name",
		},
		"snmp, ha enabled, no stale_after": {
			yaml:    snmp + "ha:\n  enabled: yes\n",
			wantErr: wantErr,
		},
		"snmp, ha enabled, stale_after set": {
			yaml: snmp + "stale_after: 120s\nha:\n  enabled: yes\n",
		},
		"snmp, no ha, no stale_after": {
			yaml: snmp,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			var c Config
			require.NoError(t, yaml.Unmarshal([]byte(test.yaml), &c))
			c.SourceType = "user"
			if test.ha != nil {
				c.HA = test.ha
			}

			err := c.Validate()

			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.wantErr)
		})
	}
}

func TestConfigHARejectsScalar(t *testing.T) {
	var c Config
	require.ErrorContains(t, yaml.Unmarshal([]byte("name: router\nha: yes\n"), &c), "ha must be a mapping")
	require.ErrorContains(t, json.Unmarshal([]byte(`{"name":"router","ha":true}`), &c), "ha must be a mapping")
}

func TestConfigCopyHAIsIndependent(t *testing.T) {
	c := &Config{VirtualNode: VirtualNode{Name: "router"}, HA: &ownershipunit.Option{Enabled: new(true)}}
	copied := c.Copy()
	*copied.HA.Enabled = false
	copied.HA.Group = "dc2"

	require.Equal(t, &ownershipunit.Option{Enabled: new(true)}, c.HA)
}
