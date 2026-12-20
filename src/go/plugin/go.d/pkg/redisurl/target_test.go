// SPDX-License-Identifier: GPL-3.0-or-later

package redisurl

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

func TestTarget(t *testing.T) {
	endpoint := func(host, port string) map[string]string {
		return map[string]string{ownershipunit.InputHost: host, ownershipunit.InputPort: port}
	}
	tests := map[string]struct {
		address   string
		want      map[string]string
		wantLocal bool
	}{
		"host and port":              {address: "redis://192.0.2.10:6380", want: endpoint("192.0.2.10", "6380")},
		"redis default port":         {address: "redis://192.0.2.10", want: endpoint("192.0.2.10", "6379")},
		"rediss default port":        {address: "rediss://192.0.2.10/0", want: endpoint("192.0.2.10", "6379")},
		"database is not part of it": {address: "redis://192.0.2.10:6380/3", want: endpoint("192.0.2.10", "6380")},
		"credentials are not part of it": {
			address: "redis://netdata:sentinel@192.0.2.10:6380",
			want:    endpoint("192.0.2.10", "6380"),
		},
		"password a reference": {
			address: "redis://:${env+urienc:REDIS_PASSWORD}@192.0.2.10:6380/0",
			want:    endpoint("192.0.2.10", "6380"),
		},
		"password a file reference": {
			address: "rediss://netdata:${file+urienc:/run/secrets/redis}@192.0.2.10",
			want:    endpoint("192.0.2.10", "6379"),
		},
		"password a reference, localhost": {
			address:   "redis://:${file+urienc:/run/secrets/redis}@localhost:6379",
			wantLocal: true,
		},
		"no host, password a reference": {address: "redis://:${env+urienc:REDIS_PASSWORD}@/0", wantLocal: true},
		"reference falls back":          {address: "${env:REDIS_URL}"},
		"no host":                       {address: "redis:///0", wantLocal: true},
		"no host, credentials":          {address: "redis://:sentinel@/0", wantLocal: true},
		"localhost":                     {address: "redis://localhost:6379", wantLocal: true},
		"unix socket":                   {address: "unix:///run/redis/redis.sock", wantLocal: true},
		"surrounding spaces, no host":   {address: " redis:///0 ", wantLocal: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Target(test.address)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got.Input)
		})
	}
}
