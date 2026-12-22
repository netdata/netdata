// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCollector_InfoValues(t *testing.T) {
	tests := map[string]struct {
		info string
		want map[string]float64
	}{
		"whole and decimal numbers": {
			info: "used_memory:2048\nmem_fragmentation_ratio:1.25\n",
			want: map[string]float64{
				"used_memory":             2048,
				"mem_fragmentation_ratio": 1250,
			},
		},
		"decimal numbers without a decimal point": {
			info: "mem_fragmentation_ratio:2\n# Commandstats\n" +
				"cmdstat_info:calls=2,usec=1100,usec_per_call=550\n" +
				"cmdstat_keys:calls=1,usec=1000000,usec_per_call=1e+06\n",
			want: map[string]float64{
				"mem_fragmentation_ratio":               2000,
				`command_calls{command="INFO"}`:         2,
				`command_usec{command="INFO"}`:          1100,
				`command_usec_per_call{command="INFO"}`: 550000,
				`command_calls{command="KEYS"}`:         1,
				`command_usec{command="KEYS"}`:          1000000,
				`command_usec_per_call{command="KEYS"}`: 1000000000,
			},
		},
		"not usable numbers": {
			info: "used_memory:NaN\nmem_fragmentation_ratio:1.0e307\ntotal_commands_processed:Inf\n" +
				"rdb_last_save_time:never\nuptime_in_seconds:\n",
			want: map[string]float64{},
		},
		"hit rate": {
			info: "keyspace_hits:1\nkeyspace_misses:2\n",
			want: map[string]float64{"keyspace_hit_rate": 33333},
		},
		"hit rate without lookups": {
			info: "keyspace_hits:0\nkeyspace_misses:0\n",
			want: map[string]float64{"keyspace_hit_rate": 0},
		},
		"hit rate without misses reported": {
			info: "keyspace_hits:4\n",
			want: map[string]float64{},
		},
		"no background save running": {
			info: "rdb_current_bgsave_time_sec:-1\n",
			want: map[string]float64{"rdb_current_bgsave_time_sec": 0},
		},
		"last save succeeded": {
			info: "rdb_last_bgsave_status:ok\n",
			want: map[string]float64{"rdb_last_save_failed": 0},
		},
		"last save failed": {
			info: "rdb_last_bgsave_status:err\n",
			want: map[string]float64{"rdb_last_save_failed": 1},
		},
		"rejected connections": {
			info: "rejected_connections:3\n",
			want: map[string]float64{"rejected_connections": 3},
		},
		"rejected connections not counted by Dragonfly": {
			info: "rejected_connections:-1\n",
			want: map[string]float64{},
		},
		"commands": {
			info: "# Commandstats\n" +
				"cmdstat_get:calls=2,usec=29,usec_per_call=14.50\n" +
				"cmdstat_config|get:calls=3,usec=0,usec_per_call=0.00,rejected_calls=0,failed_calls=0\n" +
				"cmdstat_set:calls=3,usec=bad,usec_per_call=4.50\n" +
				"cmdstat_del:calls=1,usec=2,usec_per_call=bad\n",
			want: map[string]float64{
				`command_calls{command="GET"}`:                2,
				`command_usec{command="GET"}`:                 29,
				`command_usec_per_call{command="GET"}`:        14500,
				`command_calls{command="CONFIG|GET"}`:         3,
				`command_usec{command="CONFIG|GET"}`:          0,
				`command_usec_per_call{command="CONFIG|GET"}`: 0,
			},
		},
		"databases": {
			info: "# Keyspace\n" +
				"db0:keys=4,expires=1,avg_ttl=0\n" +
				"db1:keys=1,expires=0\n" +
				"db2:keys=4,expires=bad\n",
			want: map[string]float64{
				`database_keys{db="db0"}`:         4,
				`database_expires_keys{db="db0"}`: 1,
				`database_keys{db="db1"}`:         1,
				`database_expires_keys{db="db1"}`: 0,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(newMockClient("# Server\nredis_version:7.4.0\n" + test.info))
			c.PingSamples = 0

			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}

func TestCollector_MasterLink(t *testing.T) {
	tests := map[string]struct {
		info string
		want map[string]float64
	}{
		"up": {
			info: "master_link_status:up\n",
			want: map[string]float64{
				`master_link_status{master_link_status="up"}`:   1,
				`master_link_status{master_link_status="down"}`: 0,
				"master_link_down_since_seconds":                0,
			},
		},
		"down": {
			info: "master_link_status:down\nmaster_link_down_since_seconds:15\n",
			want: map[string]float64{
				`master_link_status{master_link_status="up"}`:   0,
				`master_link_status{master_link_status="down"}`: 1,
				"master_link_down_since_seconds":                15,
			},
		},
		"down without a duration": {
			info: "master_link_status:down\n",
			want: map[string]float64{
				`master_link_status{master_link_status="up"}`:   0,
				`master_link_status{master_link_status="down"}`: 1,
			},
		},
		"unknown status": {
			info: "master_link_status:sync\n",
			want: map[string]float64{
				`master_link_status{master_link_status="up"}`:   0,
				`master_link_status{master_link_status="down"}`: 0,
			},
		},
		"no status": {
			want: map[string]float64{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(newMockClient("redis_version:7.4.0\nmaster_last_io_seconds_ago:20\n" + test.info))
			c.PingSamples = 0

			test.want["master_last_io_seconds_ago"] = 20
			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}
