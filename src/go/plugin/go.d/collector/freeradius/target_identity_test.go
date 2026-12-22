// SPDX-License-Identifier: GPL-3.0-or-later

package freeradius

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func freeradiusIdentity(t *testing.T, config string) (map[string]string, error) {
	t.Helper()
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, config)
	return identity.Input, err
}

func TestCollector_TargetIdentity(t *testing.T) {
	tests := map[string]struct {
		config    string
		want      map[string]string
		wantLocal bool
	}{
		"address and port": {
			config: "address: 192.0.2.10\nport: 8080\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "8080"},
		},
		"default port": {
			config: "address: 192.0.2.10\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "18121"},
		},
		"IPv6 address": {
			config: "address: 2001:db8::1\nport: 8080\n",
			want:   map[string]string{"host": "2001:db8::1", "port": "8080"},
		},
		"host name": {
			config: "address: Radius.Example.\n",
			want:   map[string]string{"host": "radius.example", "port": "18121"},
		},
		"default address":        {config: "{}\n", wantLocal: true},
		"localhost":              {config: "address: localhost\n", wantLocal: true},
		"port as a reference":    {config: "address: 192.0.2.10\nport: ${env:RADIUS_PORT}\n"},
		"address as a reference": {config: "address: ${env:RADIUS_HOST}\n"},
		"no address":             {config: "address: ''\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := freeradiusIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The secret does not identify the server; its address and port do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := freeradiusIdentity(t, "address: 192.0.2.10\nport: 8080\nsecret: sentinel-a\n")
	require.NoError(t, err)
	for name, config := range map[string]string{
		"secret": "address: 192.0.2.10\nport: 8080\nsecret: sentinel-b\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := freeradiusIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"address": "address: 192.0.2.11\nport: 8080\n",
		"port":    "address: 192.0.2.10\nport: 8081\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := freeradiusIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(
		t,
		New().TargetIdentity,
		"address: 192.0.2.10\nport: 8080\nsecret: sentinel-a\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"address": "192.0.2.10", "port": 8080, "secret": "sentinel-a"}`,
	)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ownershipunittest.FromYAML(
		t,
		New().TargetIdentity,
		"address: 192.0.2.10\nport: 8080\nsecret: sentinel-a\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "freeradius",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:freeradius:a4c673b33123a8a6f74ec11c20ccb1f1", unit.ID)
}
