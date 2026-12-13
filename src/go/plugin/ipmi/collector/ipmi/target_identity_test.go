// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ipmi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func ipmiIdentity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, config)
	for _, value := range identity.Input {
		require.NotContains(t, value, "sentinel", "a credential is part of the identity")
	}
	return identity, err
}

func TestCollector_TargetIdentity(t *testing.T) {
	target := func(host, port string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"host": host, "port": port}}
	}
	tests := map[string]struct {
		config    string
		want      ownershipunit.TargetIdentity
		wantLocal bool
	}{
		"lanplus": {
			config: "driver: lanplus\nhostname: 192.0.2.10\nport: 6230\nusername: admin\npassword: sentinel\n",
			want:   target("192.0.2.10", "6230"),
		},
		"lan with the default port": {
			config: "driver: lan\nhostname: 192.0.2.10\n",
			want:   target("192.0.2.10", "623"),
		},
		"port 0 is the default port": {
			config: "driver: lanplus\nhostname: 192.0.2.10\nport: 0\n",
			want:   target("192.0.2.10", "623"),
		},
		"IPv6 address": {
			config: "driver: lanplus\nhostname: 2001:DB8::1\n",
			want:   target("2001:db8::1", "623"),
		},
		"host name spelling": {
			config: "driver: lanplus\nhostname: ' BMC.Example. '\n",
			want:   target("bmc.example", "623"),
		},
		"default driver is in-band":   {config: "{}\n", wantLocal: true},
		"open driver":                 {config: "driver: open\ndevice: 1\n", wantLocal: true},
		"open driver ignores host":    {config: "driver: open\nhostname: 192.0.2.10\n", wantLocal: true},
		"lanplus to localhost":        {config: "driver: lanplus\nhostname: localhost\n", wantLocal: true},
		"lanplus to a loopback":       {config: "driver: lanplus\nhostname: 127.0.0.1\nport: 623\n", wantLocal: true},
		"lanplus without a hostname":  {config: "driver: lanplus\n"},
		"hostname as a reference":     {config: "driver: lanplus\nhostname: ${env:BMC_HOST}\n"},
		"port as a reference":         {config: "driver: lanplus\nhostname: 192.0.2.10\nport: ${env:BMC_PORT}\n"},
		"driver as a reference":       {config: "driver: ${env:IPMI_DRIVER}\nhostname: 192.0.2.10\n"},
		"unsupported driver spelling": {config: "driver: LANPLUS\nhostname: 192.0.2.10\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := ipmiIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials, the LAN driver version and collection options do not identify
// the BMC; its hostname and port do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	const base = "hostname: 192.0.2.10\nport: 623\n"
	baseline, err := ipmiIdentity(t, "driver: lanplus\n"+base)
	require.NoError(t, err)

	same := map[string]string{
		"credentials":     "driver: lanplus\n" + base + "username: admin\npassword: sentinel\nprivilege_level: operator\n",
		"lan driver":      "driver: lan\n" + base,
		"default port":    "driver: lanplus\nhostname: 192.0.2.10\n",
		"collect options": "driver: lanplus\n" + base + "collect_sel: false\nupdate_every: 30\ntimeout: 10s\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := ipmiIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	different := map[string]string{
		"hostname": "driver: lanplus\nhostname: 192.0.2.11\nport: 623\n",
		"port":     "driver: lanplus\nhostname: 192.0.2.10\nport: 624\n",
	}
	for name, config := range different {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := ipmiIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
		"driver: lanplus\nhostname: 192.0.2.10\nport: 623\npassword: sentinel\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity,
		`{"driver": "lanplus", "hostname": "192.0.2.10", "port": 623, "password": "sentinel"}`)
	require.NoError(t, err)
	assert.NotZero(t, fromYAML)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ipmiIdentity(t, "driver: lanplus\nhostname: 192.0.2.10\nusername: admin\npassword: sentinel\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "ipmi",
		Module: "ipmi",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:ipmi:ipmi:7754f0d7bd1fb094d4d2c8dd99d75701", unit.ID)
}
