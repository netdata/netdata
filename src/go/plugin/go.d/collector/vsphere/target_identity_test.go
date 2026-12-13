// SPDX-License-Identifier: GPL-3.0-or-later

package vsphere

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func TestCollector_TargetIdentity(t *testing.T) {
	ownershipunittest.AssertURLTarget(t, ownershipunittest.Endpoint{
		New:         func() ownershipunittest.Declare { return New().TargetIdentity },
		Config:      Config{},
		Key:         "url",
		Scheme:      "http",
		DefaultPort: 80,
		Default:     New().URL,
		Credentials: []string{"username", "password", "proxy_username", "proxy_password", "bearer_token_file"},
		Unit:        "target:go.d:vsphere:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

// The SOAP client reads a URL without a scheme as https.
func TestCollector_TargetIdentityWithoutScheme(t *testing.T) {
	tests := map[string]struct {
		config    string
		want      map[string]string
		wantLocal bool
	}{
		"host": {config: "url: 192.0.2.10\n", want: map[string]string{"host": "192.0.2.10", "port": "443"}},
		"host and port": {
			config: "url: 192.0.2.10:8443\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "8443"},
		},
		"host name": {
			config: "url: VCenter.Example\n",
			want:   map[string]string{"host": "vcenter.example", "port": "443"},
		},
		"same as https": {
			config: "url: https://192.0.2.10/sdk\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "443"},
		},
		"localhost": {config: "url: localhost\n", wantLocal: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, identity.Input)
		})
	}
}
