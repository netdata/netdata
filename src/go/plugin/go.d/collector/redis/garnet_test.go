// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestCollector_GarnetSampling(t *testing.T) {
	const info = "# Server\ngarnet_version:2.2.0\nmonitor_task:enabled\nuptime_in_seconds:60\n\n" +
		"# Stats\ntotal_commands_processed:12\ntotal_found:3\ntotal_notfound:1\n\n" +
		"# Clients\nconnected_clients:2\n" +
		"# Memory\nproc_physical_memory_size:4096\n"

	tests := map[string]struct {
		info string
		want map[string]float64
	}{
		"enabled": {
			info: info,
			want: map[string]float64{
				"uptime_in_seconds":        60,
				"total_commands_processed": 12,
				"keyspace_hit_rate":        75000,
				"connected_clients":        2,
				"used_memory_rss":          4096,
			},
		},
		// Stats and Clients then hold placeholders.
		"disabled": {
			info: strings.ReplaceAll(info, "monitor_task:enabled", "monitor_task:disabled"),
			want: map[string]float64{
				"uptime_in_seconds": 60,
				"used_memory_rss":   4096,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(newMockClient(test.info))
			c.PingSamples = 0

			assert.Equal(t, test.want, collectMetrics(t, c))
		})
	}
}

// Garnet scans its whole store for the keyspace section, so the section is requested less often than the others.
func TestCollector_GarnetKeyspaceRequests(t *testing.T) {
	const keys = `database_keys{db="db0"}`

	synctest.Test(t, func(t *testing.T) {
		client := newMockGarnet(t)
		c := newTestCollector(client)
		c.PingSamples = 0
		collect := func() (calls []string, mx map[string]float64) {
			client.calls = nil
			mx = collectMetrics(t, c)
			return client.calls, mx
		}

		calls, mx := collect()
		assert.Equal(t, []string{"INFO all", "INFO keyspace", "INFO commandstats"}, calls)
		assert.Equal(t, float64(6), mx[keys])

		time.Sleep(garnetKeyspaceRefreshEvery - time.Second)
		calls, mx = collect()
		assert.Equal(t, []string{"INFO all", "INFO commandstats"}, calls)
		assert.Equal(t, float64(6), mx[keys])

		// After a failed request the old counts are not repeated, and the next request waits as usual.
		reply := client.info["keyspace"]
		delete(client.info, "keyspace")
		time.Sleep(time.Second)
		calls, mx = collect()
		assert.Equal(t, []string{"INFO all", "INFO keyspace", "INFO commandstats"}, calls)
		assert.NotContains(t, mx, keys)

		client.info["keyspace"] = reply
		time.Sleep(garnetKeyspaceRefreshEvery - time.Second)
		calls, mx = collect()
		assert.Equal(t, []string{"INFO all", "INFO commandstats"}, calls)
		assert.NotContains(t, mx, keys)

		time.Sleep(time.Second)
		_, mx = collect()
		assert.Equal(t, float64(6), mx[keys])
	})
}

func TestCollector_GarnetCommandStatsFailure(t *testing.T) {
	const calls = `command_calls{command="GET"}`

	client := newMockGarnet(t)
	c := newTestCollector(client)
	assert.Contains(t, collectMetrics(t, c), calls)

	reply := client.info["commandstats"]
	delete(client.info, "commandstats")
	mx := collectMetrics(t, c)
	assert.NotContains(t, mx, calls)
	assert.Contains(t, mx, "uptime_in_seconds")

	client.info["commandstats"] = reply
	assert.Contains(t, collectMetrics(t, c), calls)
}
