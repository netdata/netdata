// SPDX-License-Identifier: GPL-3.0-or-later

package docker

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
		Key:         "address",
		Scheme:      "tcp",
		DefaultPort: 80,
		Default:     New().Address,
		Unit:        "target:go.d:docker:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

func TestCollector_TargetIdentityHosts(t *testing.T) {
	tests := map[string]struct {
		config    string
		want      map[string]string
		wantLocal bool
	}{
		"tcp": {
			config: "address: tcp://192.0.2.10:2375\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "2375"},
		},
		"tcp without a port": {
			config: "address: tcp://192.0.2.10\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "80"},
		},
		// The client sends every scheme but unix and npipe as plain HTTP to the
		// address as written.
		"https without a port": {
			config: "address: https://192.0.2.10\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "80"},
		},
		"http without a port": {
			config: "address: http://192.0.2.10\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "80"},
		},
		"https with a port": {
			config: "address: https://192.0.2.10:2376\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "2376"},
		},
		"ssh is not supported": {config: "address: ssh://192.0.2.10\n"},
		"unix socket":          {config: "address: unix:///var/run/docker.sock\n", wantLocal: true},
		"named pipe":           {config: "address: npipe:////./pipe/docker_engine\n", wantLocal: true},
		"named pipe, any case": {config: "address: NPIPE:////./pipe/docker_engine\n", wantLocal: true},
		"default":              {config: "{}\n", wantLocal: true},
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
