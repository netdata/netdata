// SPDX-License-Identifier: GPL-3.0-or-later

package redis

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
		Scheme:      "redis",
		DefaultPort: 6379,
		Default:     New().Address,
		Credentials: []string{"username", "password"},
		Unit:        "target:go.d:redis:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

func TestCollector_TargetIdentitySchemes(t *testing.T) {
	tests := map[string]struct {
		config    string
		want      map[string]string
		wantLocal bool
	}{
		"rediss default port": {
			config: "address: rediss://192.0.2.10/0\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "6379"},
		},
		"database is not part of it": {
			config: "address: redis://192.0.2.10:6380/3\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "6380"},
		},
		"no host":              {config: "address: redis:///0\n", wantLocal: true},
		"no host, credentials": {config: "address: redis://:sentinel@/0\n", wantLocal: true},
		"unix socket":          {config: "address: unix:///run/redis/redis.sock\n", wantLocal: true},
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
