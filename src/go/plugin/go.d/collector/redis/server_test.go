// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_identifyServer(t *testing.T) {
	garnet := readTestdata(t, "garnet/info_all.txt")

	tests := map[string]struct {
		reply       string
		wantServer  string
		wantVersion string
		wantErr     string
	}{
		"Redis": {
			reply:       readTestdata(t, "v6.0.9/info_all.txt"),
			wantServer:  "redis",
			wantVersion: "6.0.9",
		},
		"Valkey": {
			reply:       readTestdata(t, "valkey/info_all.txt"),
			wantServer:  "redis",
			wantVersion: "7.2.4",
		},
		"Dragonfly": {
			reply:       readTestdata(t, "dragonfly/info_all.txt"),
			wantServer:  "redis",
			wantVersion: "7.4.0",
		},
		"KeyDB": {
			reply:       readTestdata(t, "keydb/info_all.txt"),
			wantServer:  "redis",
			wantVersion: "6.3.4",
		},
		"Kvrocks": {
			reply:       readTestdata(t, "kvrocks/info_all.txt"),
			wantServer:  "kvrocks",
			wantVersion: "2.17.0",
		},
		"Garnet": {
			reply:       garnet,
			wantServer:  "garnet",
			wantVersion: "2.2.0",
		},
		"Garnet with redis_version first": {
			reply:       "redis_version:7.4.3\n" + garnet,
			wantServer:  "garnet",
			wantVersion: "2.2.0",
		},
		"Kvrocks with redis_version first": {
			reply:       "redis_version:7.0.0\nkvrocks_version:2.17.0\n",
			wantServer:  "kvrocks",
			wantVersion: "2.17.0",
		},
		"unsupported server": {
			reply:   readTestdata(t, "pika/info_all.txt"),
			wantErr: "unsupported server 'pika' (supported: redis, kvrocks, garnet)",
		},
		"empty reply": {
			wantErr: "no version",
		},
		"no version field": {
			reply:   "# Server\nos:Linux\n",
			wantErr: "no version",
		},
		"only the first version field counts": {
			reply:   "# Server\nredis_version:7\ngcc_version:9.3.0\n",
			wantErr: "unexpected version format 'redis_version:7'",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server, version, err := identifyServer(test.reply)

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.wantServer, server)
			assert.Equal(t, test.wantVersion, version)
		})
	}
}
