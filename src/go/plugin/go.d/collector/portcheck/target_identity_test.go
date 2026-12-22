// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func portcheckIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"host": {
			config: "host: 192.0.2.10\nports: [22]\n",
			want:   map[string]string{"host": "192.0.2.10", "port": ""},
		},
		"host name": {config: "host: Server.Example.\n", want: map[string]string{"host": "server.example", "port": ""}},
		"IPv6":      {config: "host: 2001:db8::1\n", want: map[string]string{"host": "2001:db8::1", "port": ""}},
		"localhost": {config: "host: localhost\nports: [22]\n", wantLocal: true},
		"loopback":  {config: "host: 127.0.0.1\n", wantLocal: true},
		"reference": {config: "host: ${env:CHECK_HOST}\n"},
		"no host":   {config: "{}\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := portcheckIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The ports a job checks are what it collects; the host identifies the target.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := portcheckIdentity(t, "host: 192.0.2.10\nports: [22, 80]\n")
	require.NoError(t, err)
	for name, config := range map[string]string{
		"ports": "host: 192.0.2.10\nports: [443]\nudp_ports: [53]\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := portcheckIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host": "host: 192.0.2.11\nports: [22, 80]\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := portcheckIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "host: 192.0.2.10\nports: [22, 80]\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity, `{"host": "192.0.2.10", "ports": [22, 80]}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "host: 192.0.2.10\nports: [22, 80]\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "portcheck",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:portcheck:29a2de2cf9b718daef2b475ee43111ee", unit.ID)
}
