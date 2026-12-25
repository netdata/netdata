// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readTestdata(t, "config.json"),
		readTestdata(t, "config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr string
	}{
		"default config": {
			config: New().Config,
		},
		"empty address": {
			wantErr: "'address' not set",
		},
		"missing scheme": {
			config: Config{
				Address: "127.0.0.1:9221",
			},
			wantErr: "invalid 'address'",
		},
		"missing CA": {
			config: Config{
				Address: "redis://@127.0.0.1:9221",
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

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		reply   string
		err     error
		wantErr string
	}{
		"Pika 3.4.0": {
			reply: string(readTestdata(t, "v3.4.0/info_all.txt")),
		},
		"only an uncharted numeric property": {
			reply: "pika_version:3.4.0\narch_bits:64",
		},
		"INFO failed": {
			err:     errors.New("unavailable"),
			wantErr: "INFO all: unavailable",
		},
		"Redis": {
			reply:   string(readTestdata(t, "redis/info_all.txt")),
			wantErr: "unsupported server",
		},
		"missing version": {
			reply:   "connected_clients:1",
			wantErr: "no version",
		},
		"invalid version": {
			reply:   "pika_version:unknown\nconnected_clients:1",
			wantErr: "invalid version",
		},
		"no numeric data": {
			reply:   "pika_version:3.4.0\nconnected_clients:unknown",
			wantErr: "no numeric metrics",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := &mockRedisClient{
				reply: test.reply,
				err:   test.err,
			}
			c := newTestCollector(t, client)

			err := c.Check(t.Context())
			assert.Equal(t, [][]string{{"all"}}, client.requests)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				_, err = collecttest.CollectScalarSeries(c)
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		reply string
		want  map[string]float64
	}{
		"Pika 3.4.0": {
			reply: string(readTestdata(t, "v3.4.0/info_all.txt")),
			want: map[string]float64{
				"total_connections_received":                     3,
				"connected_clients":                              1,
				"used_memory":                                    8198,
				"connected_slaves":                               0,
				"total_commands_processed":                       3,
				"uptime_in_seconds":                              1884,
				`command_calls{command="INFO"}`:                  1,
				`command_calls{command="SET"}`:                   2,
				`database_keys{db="db0",type="strings"}`:         0,
				`database_expires_keys{db="db0",type="strings"}`: 0,
				`database_invalid_keys{db="db0",type="strings"}`: 0,
				`database_keys{db="db0",type="hashes"}`:          0,
				`database_expires_keys{db="db0",type="hashes"}`:  0,
				`database_invalid_keys{db="db0",type="hashes"}`:  0,
				`database_keys{db="db0",type="lists"}`:           0,
				`database_expires_keys{db="db0",type="lists"}`:   0,
				`database_invalid_keys{db="db0",type="lists"}`:   0,
				`database_keys{db="db0",type="zsets"}`:           0,
				`database_expires_keys{db="db0",type="zsets"}`:   0,
				`database_invalid_keys{db="db0",type="zsets"}`:   0,
				`database_keys{db="db0",type="sets"}`:            0,
				`database_expires_keys{db="db0",type="sets"}`:    0,
				`database_invalid_keys{db="db0",type="sets"}`:    0,
			},
		},
		"multiple databases, comments and malformed rows": {
			reply: "pika_version:3.5.6\r\n" +
				"used_memory:NaN\r\nconnected_clients:Infinity\r\n" +
				"# Command_Exec_Count\r\nget:4\r\nSET:bad\r\n" +
				"# Keyspace\r\n# Start async statistics\r\n# Time:0\r\n" +
				"db0 Strings_keys=10, expires=2, invalid_keys=1\r\n" +
				"db7 Strings_keys=20, expires=6, invalid_keys=5\r\n" +
				"db7 Zsets_keys=30, expires=9, invalid_keys=3\r\n" +
				"db7 Sets_keys=31, expires=bad, invalid_keys=1\r\n" +
				"db7 Unknown_keys=32, expires=0, invalid_keys=0\r\n",
			want: map[string]float64{
				`command_calls{command="get"}`:                   4,
				`database_keys{db="db0",type="strings"}`:         10,
				`database_expires_keys{db="db0",type="strings"}`: 2,
				`database_invalid_keys{db="db0",type="strings"}`: 1,
				`database_keys{db="db7",type="strings"}`:         20,
				`database_expires_keys{db="db7",type="strings"}`: 6,
				`database_invalid_keys{db="db7",type="strings"}`: 5,
				`database_keys{db="db7",type="zsets"}`:           30,
				`database_expires_keys{db="db7",type="zsets"}`:   9,
				`database_invalid_keys{db="db7",type="zsets"}`:   3,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := &mockRedisClient{
				reply: test.reply,
			}
			c := newTestCollector(t, client)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Equal(t, [][]string{{"all"}}, client.requests)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CanceledCollection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	client := &mockRedisClient{
		reply: "pika_version:3.4.0\nconnected_clients:12",
		onInfo: func(request context.Context) {
			assert.Same(t, ctx, request)
			cancel()
		},
	}
	c := newTestCollector(t, client)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Zero(t, store.Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())
	client := &mockRedisClient{}
	c := newTestCollector(t, client)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, client.closes)
}

// Measure a warm collection and store commit with the same commands and database on each poll.
func BenchmarkCollector_Collect(b *testing.B) {
	client := &mockRedisClient{
		reply: string(readTestdata(b, "v3.4.0/info_all.txt")),
	}
	c := newTestCollector(b, client)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(b, ok)
	cycle := store.CycleController()
	collect := func() {
		client.requests = client.requests[:0]
		cycle.BeginCycle()
		if err := c.Collect(b.Context()); err != nil {
			b.Fatal(err)
		}
		if err := cycle.CommitCycleSuccess(); err != nil {
			b.Fatal(err)
		}
	}
	collect()
	b.ReportAllocs()
	for b.Loop() {
		collect()
	}
}

func readTestdata(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func newTestCollector(t testing.TB, client *mockRedisClient) *Collector {
	t.Helper()
	c := New()
	c.pdb = client
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

type mockRedisClient struct {
	reply    string
	err      error
	requests [][]string
	onInfo   func(context.Context)
	closes   int
}

func (m *mockRedisClient) Info(ctx context.Context, section ...string) *redis.StringCmd {
	m.requests = append(m.requests, section)
	if m.onInfo != nil {
		m.onInfo(ctx)
	}
	return redis.NewStringResult(m.reply, m.err)
}

func (m *mockRedisClient) Close() error {
	m.closes++
	return nil
}
