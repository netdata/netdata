// SPDX-License-Identifier: GPL-3.0-or-later

package x509check

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func x509checkIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"https": {
			config: "source: https://192.0.2.10:8080\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "8080"},
		},
		"smtp": {
			config: "source: smtp://192.0.2.10:587\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "587"},
		},
		"tcp6": {
			config: "source: tcp6://[2001:db8::1]:443\n",
			want:   map[string]string{"host": "2001:db8::1", "port": "443"},
		},
		"host name": {
			config: "source: https://Target.Example.:443\n",
			want:   map[string]string{"host": "target.example", "port": "443"},
		},
		"file":      {config: "source: file:///etc/ssl/certs/target.pem\n", wantLocal: true},
		"localhost": {config: "source: https://localhost:443\n", wantLocal: true},
		"reference": {config: "source: ${env:SOURCE}\n"},
		"no source": {config: "{}\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := x509checkIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The scheme, server name and checks do not change the endpoint.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := x509checkIdentity(t, "source: https://192.0.2.10:8080\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"scheme":      "source: tcp://192.0.2.10:8080\n",
		"server name": "source: https://192.0.2.10:8080\ntls_server_name: target.example\n",
		"checks":      "source: https://192.0.2.10:8080\ncheck_revocation_status: yes\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := x509checkIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host": "source: https://192.0.2.11:8080\n",
		"port": "source: https://192.0.2.10:8081\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := x509checkIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "source: https://192.0.2.10:8080\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity, `{"source": "https://192.0.2.10:8080"}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "source: https://192.0.2.10:8080\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "x509check",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:x509check:a4c673b33123a8a6f74ec11c20ccb1f1", unit.ID)
}
