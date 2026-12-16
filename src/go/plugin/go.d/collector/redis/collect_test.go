// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_PingLatency(t *testing.T) {
	const ms = time.Millisecond

	tests := map[string]struct {
		latencies []time.Duration // per PING; 0 fails
		want      map[string]float64
	}{
		"all answered": {
			latencies: []time.Duration{3 * ms, 1 * ms, 2 * ms},
			want: map[string]float64{
				"ping_latency_min": 1000,
				"ping_latency_max": 3000,
				"ping_latency_avg": 2000,
			},
		},
		"some failed": {
			latencies: []time.Duration{0, 4 * ms, 0},
			want: map[string]float64{
				"ping_latency_min": 4000,
				"ping_latency_max": 4000,
				"ping_latency_avg": 4000,
			},
		},
		"all failed": {
			latencies: []time.Duration{0, 0, 0},
			want:      map[string]float64{},
		},
		"no samples configured": {
			want: map[string]float64{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := newMockClient("redis_version:7.4.0\n")
				var sent int
				client.ping = func() error {
					latency := test.latencies[sent]
					sent++
					if latency == 0 {
						return errors.New("mock PING error")
					}
					time.Sleep(latency)
					return nil
				}
				c := newTestCollector(client)
				c.PingSamples = len(test.latencies)

				assert.Equal(t, test.want, collectMetrics(t, c))
				assert.Len(t, test.latencies, sent)
			})
		})
	}
}

func TestCollector_CanceledCollection(t *testing.T) {
	client := newMockClient("redis_version:7.4.0\nuptime_in_seconds:10\n")
	c := newTestCollector(client)
	ctx, cancel := context.WithCancel(t.Context())
	client.ping = func() error {
		cancel()
		return ctx.Err()
	}

	// Outside a store cycle, so publishing anything would panic.
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	assert.Equal(t, []string{"INFO all", "PING"}, client.calls)
}

func TestCollector_OptionalFeatures(t *testing.T) {
	const values = "redis_version:7.4.0\naof_current_size:120\naof_base_size:60\nmaster_link_status:down\n"
	const indicators = "aof_enabled:1\nmaster_last_io_seconds_ago:20\n"

	client := newMockClient(values)
	c := newTestCollector(client)
	c.PingSamples = 0
	assert.Empty(t, collectMetrics(t, c), "the server has never used AOF or been a replica")

	want := map[string]float64{
		"aof_current_size":                              120,
		"aof_base_size":                                 60,
		"master_last_io_seconds_ago":                    20,
		`master_link_status{master_link_status="up"}`:   0,
		`master_link_status{master_link_status="down"}`: 1,
	}
	client.info["all"] = values + indicators
	assert.Equal(t, want, collectMetrics(t, c))

	// Detection notes the features as well, and they stay without their indicators.
	c = newTestCollector(client)
	c.PingSamples = 0
	require.NoError(t, c.Check(t.Context()))
	client.info["all"] = values
	delete(want, "master_last_io_seconds_ago")
	assert.Equal(t, want, collectMetrics(t, c))

	// An up link has a down duration of zero only together with the time of the last interaction.
	client.info["all"] = values + "master_link_status:up\n"
	want[`master_link_status{master_link_status="up"}`] = 1
	want[`master_link_status{master_link_status="down"}`] = 0
	assert.Equal(t, want, collectMetrics(t, c))
}
