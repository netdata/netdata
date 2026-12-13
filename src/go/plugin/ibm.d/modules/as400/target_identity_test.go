// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package as400

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func as400Identity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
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
		"hostname and port": {
			config: "hostname: 192.0.2.10\nport: 9471\nusername: monitor\npassword: sentinel\n",
			want:   target("192.0.2.10", "9471"),
		},
		"hostname with the default port": {
			config: "hostname: 192.0.2.10\n",
			want:   target("192.0.2.10", "8471"),
		},
		"port 0 is the default port": {
			config: "hostname: 192.0.2.10\nport: 0\n",
			want:   target("192.0.2.10", "8471"),
		},
		"host name spelling": {
			config: "hostname: ' IBMi.Example. '\n",
			want:   target("ibmi.example", "8471"),
		},
		"dsn": {
			config: "dsn: 'Driver={IBM i Access ODBC Driver};System=192.0.2.10;Uid=monitor;Pwd=sentinel'\n",
			want:   target("192.0.2.10", "8471"),
		},
		"dsn with a port": {
			config: "dsn: 'Driver={IBM i Access ODBC Driver};SYSTEM=192.0.2.10;PORT=9471;PWD={sentinel;SYSTEM=x}'\n",
			want:   target("192.0.2.10", "9471"),
		},
		"dsn replaces hostname": {
			config: "dsn: 'System=192.0.2.11;Uid=monitor'\nhostname: 192.0.2.10\nport: 9471\n",
			want:   target("192.0.2.11", "8471"),
		},
		"blank dsn keeps hostname": {
			config: "dsn: '  '\nhostname: 192.0.2.10\n",
			want:   target("192.0.2.10", "8471"),
		},
		"localhost":                {config: "hostname: localhost\n", wantLocal: true},
		"dsn with a loopback host": {config: "dsn: 'System=127.0.0.1;Uid=monitor'\n", wantLocal: true},
		"default configuration":    {config: "{}\n"},
		"dsn without a system":     {config: "dsn: 'DSN=IBMI;Uid=monitor;Pwd=sentinel'\nhostname: 192.0.2.10\n"},
		"dsn repeating system":     {config: "dsn: 'System=192.0.2.10;System=192.0.2.11'\n"},
		"dsn with open brace":      {config: "dsn: 'System=192.0.2.10;Pwd={sentinel'\n"},
		"dsn as a reference":       {config: "dsn: ${store:vault:ibmi:dsn}\n"},
		"hostname as a reference":  {config: "hostname: ${env:IBMI_HOST}\n"},
		"port as a reference":      {config: "hostname: 192.0.2.10\nport: ${env:IBMI_PORT}\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := as400Identity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials, the driver, the library list and collection options do not
// identify the system; its host and port do, written as options or as a dsn.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	const base = "hostname: 192.0.2.10\nport: 8471\n"
	baseline, err := as400Identity(t, base)
	require.NoError(t, err)

	same := map[string]string{
		"credentials":     base + "username: monitor\npassword: sentinel\n",
		"library list":    base + "database: MYLIB\n",
		"driver and ssl":  base + "odbc_driver: IBM i Access ODBC Driver 64-bit\nuse_ssl: true\n",
		"collect options": base + "collect_disk_metrics: false\nupdate_every: 10\n",
		"equivalent dsn":  "dsn: 'Driver={IBM i Access ODBC Driver};System=192.0.2.10;Uid=monitor;Pwd=sentinel'\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := as400Identity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	different := map[string]string{
		"host":     "hostname: 192.0.2.11\nport: 8471\n",
		"port":     "hostname: 192.0.2.10\nport: 9471\n",
		"dsn host": "dsn: 'System=192.0.2.11'\n",
		"dsn port": "dsn: 'System=192.0.2.10;Port=9471'\n",
	}
	for name, config := range different {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := as400Identity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
		"hostname: 192.0.2.10\nport: 8471\nusername: monitor\npassword: sentinel\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity,
		`{"hostname": "192.0.2.10", "port": 8471, "username": "monitor", "password": "sentinel"}`)
	require.NoError(t, err)
	assert.NotZero(t, fromYAML)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := as400Identity(t, "hostname: 192.0.2.10\nusername: monitor\npassword: sentinel\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "ibm.d",
		Module: "as400",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:ibm.d:as400:041b2e6ab9287f6a9349cabe67a8ea5d", unit.ID)
}
