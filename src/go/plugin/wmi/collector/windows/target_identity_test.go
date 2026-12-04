// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func wmiTargetIdentity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	return ownershipunittest.FromYAML(t, New().TargetIdentity, config)
}

func TestCollector_TargetIdentity(t *testing.T) {
	endpoint := func(v string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"endpoint": v}}
	}
	tests := map[string]struct {
		config  string
		want    ownershipunit.TargetIdentity
		wantErr bool
	}{
		"IPv4":                        {config: "host: 192.0.2.10\n", want: endpoint("192.0.2.10")},
		"IPv4-mapped IPv6":            {config: "host: '::ffff:192.0.2.10'\n", want: endpoint("192.0.2.10")},
		"IPv6 with a zone":            {config: "host: 'FE80::1%eth0'\n", want: endpoint("fe80::1%eth0")},
		"DNS name case and dot":       {config: "host: ' Win-Host.Example.  '\n", want: endpoint("win-host.example")},
		"secret reference as written": {config: "host: ${env:WINDOWS_HOST}\n", want: endpoint("${env:WINDOWS_HOST}")},
		"reference inside a name":     {config: "host: ${env:SITE}.Example\n", want: endpoint("${env:SITE}.Example")},
		"no host":                     {config: "username: monitor\n", wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := wmiTargetIdentity(t, test.config)

			if test.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials, transport and authentication settings do not identify the
// host; the endpoint does.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	const base = "host: 192.0.2.10\n"
	baseline, err := wmiTargetIdentity(t, base)
	require.NoError(t, err)

	same := map[string]string{
		"credentials": base + "username: monitor\npassword: sentinel-password\n",
		"transport":   base + "transport: winrm\ntls_ca: /etc/ssl/ca.pem\n",
		"auth":        base + "auth: kerberos\nkdc: [kdc.example]\n",
		"timing":      base + "update_every: 30\ntimeout: 20s\nping: yes\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := wmiTargetIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	got, err := wmiTargetIdentity(t, "host: 192.0.2.11\n")
	require.NoError(t, err)
	assert.NotEqual(t, baseline, got)
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := wmiTargetIdentity(t, "host: 192.0.2.10\npassword: sentinel-password\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "wmi",
		Module: "windows",
		Name:   "dc1",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)

	assert.Equal(t, "target:wmi:windows:13b53a0a955156fbb4be3ef2d80e1950", unit.ID)
	assert.NotContains(t, unit.ID, "192.0.2.10")
	assert.NotContains(t, unit.ID, "sentinel")
}

// The declaration decodes only keys of the collector's configuration.
func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := wmiTargetIdentity(t, "host: Win-Host.Example\ntimeout: 20s\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity, `{"host": "Win-Host.Example", "timeout": 20}`)
	require.NoError(t, err)

	assert.Equal(t, fromYAML, fromJSON)
}

// References that differ only in case name different values, so they are
// different targets; host names that differ only in case are one host.
func TestCollector_TargetIdentityCase(t *testing.T) {
	identity := func(config string) ownershipunit.TargetIdentity {
		t.Helper()
		got, err := wmiTargetIdentity(t, config)
		require.NoError(t, err)
		return got
	}

	assert.NotEqual(t, identity("host: ${env:WINDOWS_HOST}\n"), identity("host: ${env:windows_host}\n"))
	assert.Equal(t, identity("host: Win-Host.Example\n"), identity("host: win-host.example\n"))
}
