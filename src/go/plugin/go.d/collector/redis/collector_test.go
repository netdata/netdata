// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"encoding/json"
	"maps"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{},
		[]byte(readTestdata(t, "config.json")), []byte(readTestdata(t, "config.yaml")))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr string
	}{
		"default config": {
			config: New().Config,
		},
		"address not set": {
			config:  Config{},
			wantErr: "'address' not set",
		},
		"address without a scheme": {
			config: Config{
				Address: "127.0.0.1:6379",
			},
			wantErr: "invalid 'address'",
		},
		"missing CA file": {
			config: Config{
				Address: "redis://127.0.0.1:6379",
				TLSConfig: tlscfg.TLSConfig{
					TLSCA: "testdata/tls",
				},
			},
			wantErr: "testdata/tls",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			t.Cleanup(func() { c.Cleanup(t.Context()) })

			err := c.Init(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

// Detection needs one request: INFO ALL tells the server and its optional features.
func TestCollector_Check(t *testing.T) {
	client := newMockGarnet(t)
	c := newTestCollector(client)

	require.NoError(t, c.Check(t.Context()))

	assert.Equal(t, []string{"INFO all"}, client.calls)
}

func TestCollector_UnusableServer(t *testing.T) {
	tests := map[string]struct {
		client  *mockClient
		wantErr string
	}{
		"INFO fails": {
			client:  &mockClient{},
			wantErr: "INFO all: mock INFO all error",
		},
		"unsupported server": {
			client:  newMockClient(readTestdata(t, "pika/info_all.txt")),
			wantErr: "unsupported server 'pika'",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(test.client)

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			assert.ErrorContains(t, c.Collect(t.Context()), test.wantErr)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	garnetWithoutCommandStats := newMockGarnet(t)
	garnetWithoutCommandStats.info["commandstats"] = readTestdata(t, "garnet/info_commandstats_disabled.txt")

	// Garnet counts calls but does not measure execution times.
	garnetMetrics := readWantMetrics(t, "garnet")
	maps.Copy(garnetMetrics, map[string]float64{
		`command_calls{command="CLIENT|SETINFO"}`: 2,
		`command_calls{command="DBSIZE"}`:         1,
		`command_calls{command="GET"}`:            1,
		`command_calls{command="HELLO"}`:          1,
		`command_calls{command="HSET"}`:           1,
		`command_calls{command="INFO"}`:           4,
		`command_calls{command="LPUSH"}`:          1,
		`command_calls{command="PING"}`:           1,
		`command_calls{command="SET"}`:            3,
	})

	tests := map[string]struct {
		client *mockClient
		want   map[string]float64
	}{
		"Redis 6.0.9": {
			client: newMockClient(readTestdata(t, "v6.0.9/info_all.txt")),
			want:   readWantMetrics(t, "v6.0.9"),
		},
		"Valkey 9.1.2": {
			client: newMockClient(readTestdata(t, "valkey/info_all.txt")),
			want:   readWantMetrics(t, "valkey"),
		},
		"Dragonfly 2.0.0": {
			client: newMockClient(readTestdata(t, "dragonfly/info_all.txt")),
			want:   readWantMetrics(t, "dragonfly"),
		},
		"KeyDB 6.3.4": {
			client: newMockClient(readTestdata(t, "keydb/info_all.txt")),
			want:   readWantMetrics(t, "keydb"),
		},
		"Kvrocks 2.17.0": {
			client: newMockClient(readTestdata(t, "kvrocks/info_all.txt")),
			want:   readWantMetrics(t, "kvrocks"),
		},
		"Garnet 2.2.0": {
			client: newMockGarnet(t),
			want:   garnetMetrics,
		},
		"Garnet 2.2.0 without command statistics": {
			client: garnetWithoutCommandStats,
			want:   readWantMetrics(t, "garnet"),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The bubble's clock starts in 2000. Move it to when the fixtures with a recent save were captured.
				time.Sleep(time.Until(time.Unix(1791035101, 0)))
				c := newTestCollector(test.client)
				require.NoError(t, c.Check(t.Context()))

				assert.Equal(t, test.want, collectMetrics(t, c))
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			})
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	assert.NotPanics(t, func() { New().Cleanup(t.Context()) })

	client := newMockClient("")
	newTestCollector(client).Cleanup(t.Context())
	assert.True(t, client.closed)
}

// readWantMetrics reads the metrics expected from the INFO fixtures in the same directory. Write them by hand from the
// fixture, not from the collector's output.
func readWantMetrics(t *testing.T, dir string) map[string]float64 {
	t.Helper()
	var want map[string]float64
	require.NoError(t, json.Unmarshal([]byte(readTestdata(t, dir+"/metrics.json")), &want))
	require.NotEmpty(t, want)
	return want
}

func collectMetrics(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	mx, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	return mx
}
