// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		config  Config
		wantErr string
	}{
		"defaults": {
			config: defaultConfig(),
		},
		"no address": {
			wantErr: "address is not set",
		},
		"address without a scheme": {
			config: Config{
				Address: "127.0.0.1:9221",
			},
			wantErr: "invalid address",
		},
		"missing CA file": {
			config: Config{
				Address: "rediss://127.0.0.1:9221",
				TLSConfig: tlscfg.TLSConfig{
					TLSCA: "testdata/missing.pem",
				},
			},
			wantErr: "testdata/missing.pem",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = tc.config
			defer c.Cleanup(t.Context())

			err := c.Init(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		file string
		want map[string]float64
	}{
		"3.4.0": {
			file: "testdata/v3.4.0/info_all.txt",
			want: map[string]float64{
				"connected_clients":                              1,
				"connected_slaves":                               0,
				"total_commands_processed":                       3,
				"total_connections_received":                     3,
				"uptime_in_seconds":                              1884,
				"used_memory":                                    8198,
				`command_calls{command="INFO"}`:                  1,
				`command_calls{command="SET"}`:                   2,
				`database_expires_keys{db="db0",type="hashes"}`:  0,
				`database_expires_keys{db="db0",type="lists"}`:   0,
				`database_expires_keys{db="db0",type="sets"}`:    0,
				`database_expires_keys{db="db0",type="strings"}`: 0,
				`database_expires_keys{db="db0",type="zsets"}`:   0,
				`database_invalid_keys{db="db0",type="hashes"}`:  0,
				`database_invalid_keys{db="db0",type="lists"}`:   0,
				`database_invalid_keys{db="db0",type="sets"}`:    0,
				`database_invalid_keys{db="db0",type="strings"}`: 0,
				`database_invalid_keys{db="db0",type="zsets"}`:   0,
				`database_keys{db="db0",type="hashes"}`:          0,
				`database_keys{db="db0",type="lists"}`:           0,
				`database_keys{db="db0",type="sets"}`:            0,
				`database_keys{db="db0",type="strings"}`:         0,
				`database_keys{db="db0",type="zsets"}`:           0,
			},
		},
		// Three databases, after a key scan.
		"3.5.6": {
			file: "testdata/v3.5.6/info_all.txt",
			want: map[string]float64{
				"connected_clients":                              1,
				"connected_slaves":                               1,
				"total_commands_processed":                       562,
				"total_connections_received":                     281473480945966,
				"uptime_in_seconds":                              118,
				"used_memory":                                    144288,
				`command_calls{command="EXPIRE"}`:                97,
				`command_calls{command="FLUSHALL"}`:              1,
				`command_calls{command="HSET"}`:                  84,
				`command_calls{command="INFO"}`:                  5,
				`command_calls{command="RPUSH"}`:                 87,
				`command_calls{command="SADD"}`:                  93,
				`command_calls{command="SELECT"}`:                6,
				`command_calls{command="SET"}`:                   90,
				`command_calls{command="SETEX"}`:                 6,
				`command_calls{command="XADD"}`:                  3,
				`command_calls{command="ZADD"}`:                  90,
				`database_expires_keys{db="db0",type="hashes"}`:  3,
				`database_expires_keys{db="db0",type="lists"}`:   4,
				`database_expires_keys{db="db0",type="sets"}`:    6,
				`database_expires_keys{db="db0",type="strings"}`: 2,
				`database_expires_keys{db="db0",type="zsets"}`:   5,
				`database_expires_keys{db="db1",type="hashes"}`:  1,
				`database_expires_keys{db="db1",type="lists"}`:   2,
				`database_expires_keys{db="db1",type="sets"}`:    4,
				`database_expires_keys{db="db1",type="strings"}`: 7,
				`database_expires_keys{db="db1",type="zsets"}`:   3,
				`database_expires_keys{db="db2",type="hashes"}`:  6,
				`database_expires_keys{db="db2",type="lists"}`:   7,
				`database_expires_keys{db="db2",type="sets"}`:    2,
				`database_expires_keys{db="db2",type="strings"}`: 5,
				`database_expires_keys{db="db2",type="zsets"}`:   1,
				`database_invalid_keys{db="db0",type="hashes"}`:  3,
				`database_invalid_keys{db="db0",type="lists"}`:   4,
				`database_invalid_keys{db="db0",type="sets"}`:    2,
				`database_invalid_keys{db="db0",type="strings"}`: 2,
				`database_invalid_keys{db="db0",type="zsets"}`:   1,
				`database_invalid_keys{db="db1",type="hashes"}`:  4,
				`database_invalid_keys{db="db1",type="lists"}`:   1,
				`database_invalid_keys{db="db1",type="sets"}`:    3,
				`database_invalid_keys{db="db1",type="strings"}`: 3,
				`database_invalid_keys{db="db1",type="zsets"}`:   2,
				`database_invalid_keys{db="db2",type="hashes"}`:  1,
				`database_invalid_keys{db="db2",type="lists"}`:   2,
				`database_invalid_keys{db="db2",type="sets"}`:    4,
				`database_invalid_keys{db="db2",type="strings"}`: 4,
				`database_invalid_keys{db="db2",type="zsets"}`:   3,
				`database_keys{db="db0",type="hashes"}`:          19,
				`database_keys{db="db0",type="lists"}`:           19,
				`database_keys{db="db0",type="sets"}`:            23,
				`database_keys{db="db0",type="strings"}`:         19,
				`database_keys{db="db0",type="zsets"}`:           23,
				`database_keys{db="db1",type="hashes"}`:          23,
				`database_keys{db="db1",type="lists"}`:           27,
				`database_keys{db="db1",type="sets"}`:            27,
				`database_keys{db="db1",type="strings"}`:         23,
				`database_keys{db="db1",type="zsets"}`:           27,
				`database_keys{db="db2",type="hashes"}`:          31,
				`database_keys{db="db2",type="lists"}`:           31,
				`database_keys{db="db2",type="sets"}`:            31,
				`database_keys{db="db2",type="strings"}`:         27,
				`database_keys{db="db2",type="zsets"}`:           31,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, string(readFile(t, tc.file)))
			c := newTestCollector(t, srv.address)

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

			assert.EqualValues(t, 1, srv.connections.Load())
		})
	}
}

func TestCollector_FailedQuery(t *testing.T) {
	for name, tc := range map[string]struct {
		reply   string
		wantErr string
	}{
		"password required": {
			reply:   "-ERR NOAUTH Authentication required.",
			wantErr: "command 'INFO all': ERR NOAUTH Authentication required.",
		},
		"another server": {
			reply:   string(readFile(t, "testdata/redis/info_all.txt")),
			wantErr: "command 'INFO all': the reply has no pika_version",
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, tc.reply)
			c := newTestCollector(t, srv.address)

			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, c.MetricStore().Read().HostScopes())

			srv.setReply("pika_version:3.5.6\nconnected_clients:8\n")
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{"connected_clients": 8}, got)
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	srv := newTestServer(t, "pika_version:3.5.6\nconnected_clients:8\n")
	srv.onInfo = cancel
	c := newTestCollector(t, srv.address)

	// Outside a store cycle, so a write to the store would panic.
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// The deadline of the caller ends a command before the timeout of the job does.
func TestCollector_Deadline(t *testing.T) {
	srv := newTestServer(t, "")
	srv.onInfo = func() { <-t.Context().Done() }
	c := newTestCollector(t, srv.address)

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	assert.ErrorIs(t, c.Check(ctx), context.DeadlineExceeded)
	assert.Less(t, time.Since(start), c.Timeout.Duration())
}

// A replica does not report the number of its replicas. After a failover the chart waits for the next one.
func TestCollector_ReplicasChartAfterFailover(t *testing.T) {
	const replica = "pika_version:3.5.6\nrole:slave\n"
	const master = "pika_version:3.5.6\nrole:master\nconnected_slaves:2\n"

	srv := newTestServer(t, master)
	c := newTestCollector(t, srv.address)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)

	srv.setReply(replica)
	for range 25 { // longer than a chart lives without values by default
		plan := collecttest.CollectPlan(t, c, engine)
		for _, action := range plan.Actions {
			require.IsType(t, chartengine.UpdateChartAction{}, action)
		}
	}
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())

	srv := newTestServer(t, "pika_version:3.5.6\n")
	c := newTestCollector(t, srv.address)
	require.NoError(t, c.Check(t.Context()))
	require.EqualValues(t, 1, srv.open.Load())

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Eventually(t, func() bool { return srv.open.Load() == 0 }, 5*time.Second, 5*time.Millisecond)
}

func newTestCollector(t *testing.T, address string) *Collector {
	t.Helper()
	c := New()
	c.Address = address
	c.Timeout = confopt.Duration(10 * time.Second) // for a slow CI machine
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
