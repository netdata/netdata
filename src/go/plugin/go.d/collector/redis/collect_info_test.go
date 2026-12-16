// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func TestCollector_CommandTimingAvailability(t *testing.T) {
	for name, test := range map[string]struct {
		server string
		stats  string
		want   map[string]float64
	}{
		"garnet placeholders": {
			server: "garnet",
			stats:  "calls=3,usec=0,usec_per_call=0.00",
			want: map[string]float64{
				`command_calls{command="GET"}`: 3,
			},
		},
		"redis measured zero": {
			server: "redis",
			stats:  "calls=3,usec=0,usec_per_call=0.00",
			want: map[string]float64{
				`command_calls{command="GET"}`:         3,
				`command_usec{command="GET"}`:          0,
				`command_usec_per_call{command="GET"}`: 0,
			},
		},
		"kvrocks measured duration": {
			server: "kvrocks",
			stats:  "calls=3,usec=6,usec_per_call=2.00",
			want: map[string]float64{
				`command_calls{command="GET"}`:         3,
				`command_usec{command="GET"}`:          6,
				`command_usec_per_call{command="GET"}`: 2000,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			info := fmt.Sprintf(
				"# Server\n%s_version:2.2.0\n\n# Commandstats\ncmdstat_get:%s\n",
				test.server,
				test.stats,
			)
			c := newInfoOnlyCollector(t, map[string][]byte{"all": []byte(info), "keyspace": {}, "commandstats": {}})
			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}

func TestCollector_GarnetSamplingAvailability(t *testing.T) {
	for name, test := range map[string]struct {
		monitor string
		want    map[string]float64
	}{
		"disabled": {monitor: "disabled", want: map[string]float64{}},
		"enabled": {
			monitor: "enabled",
			want: map[string]float64{
				"connected_clients": 2, "total_commands_processed": 12,
				"total_connections_received": 3, "total_net_input_bytes": 128,
				"total_net_output_bytes": 256, "rejected_connections": 0,
				"keyspace_hit_rate": 75000,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			info := "# Server\ngarnet_version:2.2.0\nmonitor_task:" + test.monitor + "\nuptime_in_seconds:60\n\n" +
				"# Stats\ntotal_commands_processed:12\ntotal_connections_received:3\nrejected_connections:0\n" +
				"total_net_input_bytes:128\ntotal_net_output_bytes:256\ntotal_found:3\ntotal_notfound:1\n\n" +
				"# Clients\nconnected_clients:2\n# Memory\nproc_physical_memory_size:4096\n\n" +
				"# Persistence_DB_0\nrdb_last_bgsave_status:ok\n"
			c := newInfoOnlyCollector(t, map[string][]byte{
				"all": []byte(info), "keyspace": []byte("# Keyspace\ndb0:keys=6,expires=1\n"),
				"commandstats": []byte("# Commandstats\ncmdstat_get:calls=3,usec=0,usec_per_call=0.00\n"),
			})
			for k, v := range map[string]float64{
				"uptime_in_seconds":               60,
				"used_memory_rss":                 4096,
				"rdb_last_bgsave_status":          0,
				`database_keys{db="db0"}`:         6,
				`database_expires_keys{db="db0"}`: 1,
				`command_calls{command="GET"}`:    3,
			} {
				test.want[k] = v
			}
			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}

func TestCollector_ReplicationDowntimeAvailability(t *testing.T) {
	for name, test := range map[string]struct {
		status   string
		duration string
		want     map[string]float64
	}{
		"up without duration": {status: "up", want: map[string]float64{
			`master_link_status{master_link_status="up"}`:   1,
			`master_link_status{master_link_status="down"}`: 0,
			"master_link_down_since_seconds":                0,
		}},
		"down without duration": {status: "down", want: map[string]float64{
			`master_link_status{master_link_status="up"}`:   0,
			`master_link_status{master_link_status="down"}`: 1,
		}},
		"down with measured duration": {
			status:   "down",
			duration: "master_link_down_since_seconds:15\n",
			want: map[string]float64{
				`master_link_status{master_link_status="up"}`:   0,
				`master_link_status{master_link_status="down"}`: 1,
				"master_link_down_since_seconds":                15,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newInfoOnlyCollector(t, map[string][]byte{
				"all": []byte("# Server\nkvrocks_version:2.17.0\n\n# Replication\n" +
					"master_link_status:" + test.status + "\nmaster_last_io_seconds_ago:20\n" + test.duration),
			})
			test.want["master_last_io_seconds_ago"] = 20
			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}

func TestCollector_RejectedConnectionsAvailability(t *testing.T) {
	for name, test := range map[string]struct {
		value string
		want  map[string]float64
	}{
		"unsupported sentinel": {value: "-1", want: map[string]float64{}},
		"measured zero":        {value: "0", want: map[string]float64{"rejected_connections": 0}},
		"measured rejections":  {value: "3", want: map[string]float64{"rejected_connections": 3}},
	} {
		t.Run(name, func(t *testing.T) {
			c := newInfoOnlyCollector(t, map[string][]byte{
				"all": []byte("# Server\nredis_version:7.4.0\n\n# Stats\nrejected_connections:" + test.value + "\n"),
			})
			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}

func TestCollector_MalformedInfoProperties(t *testing.T) {
	info := "redis_version:7.4.0\n# Stats\nkeyspace_misses:2\nkeyspace_hits:1\n" +
		"# Commandstats\ncmdstat_del:calls=1,usec=2,usec_per_call=bad\ncmdstat_get:calls=3,usec=xyz,usec_per_call=4.5\n" +
		"# Keyspace\ndb0:keys=4,expires=bad\ndb1:keys=1,expires=0\n"
	c := newInfoOnlyCollector(t, map[string][]byte{"all": []byte(info)})
	assert.Equal(t, map[string]float64{
		"keyspace_hit_rate":               33333,
		`database_keys{db="db1"}`:         1,
		`database_expires_keys{db="db1"}`: 0,
	}, collectMetrics(t, c))
}

func TestCollector_InvalidNumbers(t *testing.T) {
	c := newInfoOnlyCollector(t, map[string][]byte{
		"all": []byte("# Server\nredis_version:7.4.0\n\n# Persistence\nrdb_last_save_time:never\n" +
			"used_memory:NaN\nmem_fragmentation_ratio:1.0e307\ntotal_commands_processed:Inf\nkeyspace_hits:4\n"),
	})

	assert.Equal(t, map[string]float64{}, collectMetrics(t, c))
}

// newInfoOnlyCollector returns an initialized collector that serves the given INFO sections and sends no PINGs.
func newInfoOnlyCollector(t *testing.T, info map[string][]byte) *Collector {
	t.Helper()
	c := newTestCollector(t, &mockRedisClient{
		info: info,
	})
	c.PingSamples = 0
	return c
}

// Parsing and publishing are linear in INFO bytes and series. Warm the instrument handles before timing.
func BenchmarkCollectorCollectInfo(b *testing.B) {
	garnetEnabled := strings.ReplaceAll(string(dataGarnetInfoAll), "monitor_task:disabled", "monitor_task:enabled")
	for name, test := range map[string]struct{ server, info string }{
		"redis":           {server: "redis", info: string(dataVer609InfoAll)},
		"kvrocks":         {server: "kvrocks", info: string(dataKvrocksInfoAll)},
		"garnet_disabled": {server: "garnet", info: string(dataGarnetInfoAll) + string(dataGarnetInfoCommandstats)},
		"garnet_enabled":  {server: "garnet", info: garnetEnabled + string(dataGarnetInfoCommandstats)},
	} {
		b.Run(name, func(b *testing.B) {
			c := New()
			require.NoError(b, c.Init(context.Background()))
			c.server = test.server
			b.Cleanup(func() { c.Cleanup(context.Background()) })
			store, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(b, ok)
			cc := store.CycleController()
			publish := func() {
				cc.BeginCycle()
				c.parseInfo(test.info, false)
				if err := cc.CommitCycleSuccess(); err != nil {
					b.Fatal(err)
				}
			}
			publish()
			b.ReportAllocs()
			for b.Loop() {
				publish()
			}
		})
	}
}
