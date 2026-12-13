// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func phpfpmIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"url": {
			config: "url: http://192.0.2.10:8080/status?full&json\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "8080"},
		},
		"url default port": {
			config: "url: http://192.0.2.10/status\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "80"},
		},
		"address": {
			config: "address: 192.0.2.10:9000\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "9000"},
		},
		"address before url": {
			config: "address: 192.0.2.10:9000\nurl: http://192.0.2.11/status\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "9000"},
		},
		"socket":                {config: "socket: /run/php/php-fpm.sock\n", wantLocal: true},
		"socket before address": {config: "socket: /run/php/php-fpm.sock\naddress: 192.0.2.10:9000\n", wantLocal: true},
		"default":               {config: "{}\n", wantLocal: true},
		"local address":         {config: "address: 127.0.0.1:9000\n", wantLocal: true},
		"reference":             {config: "url: ${env:STATUS_URL}\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := phpfpmIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The path and the FastCGI status path do not change the endpoint.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := phpfpmIdentity(t, "address: 192.0.2.10:8080\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"fcgi path":          "address: 192.0.2.10:8080\nfcgi_path: /other-status\n",
		"url, same endpoint": "url: http://192.0.2.10:8080/other\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := phpfpmIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host": "address: 192.0.2.11:8080\n",
		"port": "address: 192.0.2.10:8081\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := phpfpmIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "address: 192.0.2.10:8080\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity, `{"address": "192.0.2.10:8080"}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "address: 192.0.2.10:8080\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "phpfpm",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:phpfpm:a4c673b33123a8a6f74ec11c20ccb1f1", unit.ID)
}
