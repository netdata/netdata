// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
		configure func(*Collector)
		wantErr   string
	}{
		"defaults":   {configure: func(*Collector) {}},
		"TLS":        {configure: func(c *Collector) { c.UseTLS = true }},
		"no address": {configure: func(c *Collector) { c.Address = "" }, wantErr: "address is not set"},
		"missing CA": {
			configure: func(c *Collector) {
				c.UseTLS = true
				c.TLSCA = "testdata/missing.pem"
			},
			wantErr: "testdata/missing.pem",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			tc.configure(c)
			err := c.Init(t.Context())
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	c := newTestCollector(t, string(readFile(t, "testdata/v3.9/mntr.txt")))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		want  map[string]float64
	}{
		"3.9": {
			reply: string(readFile(t, "testdata/v3.9/mntr.txt")),
			want: serverSamples("standalone", map[string]float64{
				"zk_outstanding_requests":       0,
				"zk_min_latency":                0,
				"zk_avg_latency":                0,
				"zk_max_latency":                0,
				"zk_stale_requests":             0,
				"zk_stale_requests_dropped":     0,
				"zk_num_alive_connections":      1,
				"zk_connection_drop_count":      0,
				"zk_connection_rejected":        0,
				"zk_auth_failed_count":          0,
				"zk_global_sessions":            0,
				"zk_throttled_ops":              0,
				"zk_packets_received":           452,
				"zk_packets_sent":               1353,
				"zk_open_file_descriptor_count": 77,
				"zk_max_file_descriptor_count":  1048576,
				"zk_znode_count":                5,
				"zk_ephemerals_count":           0,
				"zk_watch_count":                0,
				"zk_approximate_data_size":      44,
				"zk_uptime":                     488178,
			}),
		},
		"3.4 has fewer statistics": {
			reply: string(readFile(t, "testdata/v3.4/mntr.txt")),
			want: serverSamples("standalone", map[string]float64{
				"zk_outstanding_requests":       0,
				"zk_min_latency":                0,
				"zk_avg_latency":                0,
				"zk_max_latency":                0,
				"zk_num_alive_connections":      1,
				"zk_packets_received":           529,
				"zk_packets_sent":               528,
				"zk_open_file_descriptor_count": 27,
				"zk_max_file_descriptor_count":  524288,
				"zk_znode_count":                4,
				"zk_ephemerals_count":           0,
				"zk_watch_count":                0,
				"zk_approximate_data_size":      27,
			}),
		},
		"Prometheus metrics provider sends decimals": {
			reply: "zk_server_state\tleader\n" +
				"zk_avg_latency\t1.25\n" +
				"zk_packets_received\t1.3592416E7\n" +
				"zk_jvm_gc_collection_seconds_count{gc=\"G1 Young Generation\",}\t5.0\n" +
				"zk_znode_count\t5.0\n",
			want: serverSamples("leader", map[string]float64{
				"zk_avg_latency":      1.25,
				"zk_packets_received": 13592416,
				"zk_znode_count":      5,
			}),
		},
		"invalid values": {
			reply: "zk_version\t3.9.3\n" +
				"zk_znode_count\t5\n" +
				"zk_watch_count\tmany\n" +
				"zk_ephemerals_count\t\n" +
				"zk_uptime\tNaN\n" +
				"zk_packets_sent\tInfinity\n" +
				"zk_packets_received\n",
			want: map[string]float64{
				"zk_znode_count": 5,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.reply)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			assert.Equal(t, tc.want, samples(c))
		})
	}

	t.Run("has a chart dimension for each metric", func(t *testing.T) {
		c := newTestCollector(t, string(readFile(t, "testdata/v3.9/mntr.txt")))
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	})
}

func TestCollector_ServerState(t *testing.T) {
	for state, wantActive := range map[string]string{
		"leader":     "leader",
		"follower":   "follower",
		"observer":   "observer",
		"standalone": "standalone",
		"read-only":  "",
	} {
		t.Run(state, func(t *testing.T) {
			c := newTestCollector(t, "zk_version\t3.9.3\nzk_server_state\t"+state+"\n")
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, serverSamples(wantActive, nil), samples(c))
		})
	}
}

func TestCollector_LargeReply(t *testing.T) {
	// ZooKeeper 3.6 and later adds 10 lines for each top-level znode that clients read and write.
	var reply strings.Builder
	reply.WriteString("zk_version\t3.9.3\n")
	for i := range 5000 {
		_, _ = fmt.Fprintf(&reply, "zk_p99_app%d_write_per_namespace\t11\n", i)
	}
	reply.WriteString("zk_znode_count\t5\n")

	c := newTestCollector(t, reply.String())
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"zk_znode_count": 5}, samples(c))
}

func TestCollector_TLS(t *testing.T) {
	const reply = "zk_znode_count\t5\n"

	// The test server only lends its certificate, which no system trust store has.
	server := httptest.NewUnstartedServer(nil)
	server.StartTLS()
	t.Cleanup(server.Close)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: server.TLS.Certificates,
	})
	require.NoError(t, err)
	address := serveMntr(t, listener, reply)

	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   string
	}{
		"skip verification": {
			configure: func(c *Collector) { c.InsecureSkipVerify = true },
		},
		"use_tls without other options verifies the server": {
			configure: func(*Collector) {},
			wantErr:   "certificate",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = address
			c.Timeout = confopt.Duration(30 * time.Second)
			c.UseTLS = true
			tc.configure(c)
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply   string
		wantErr string
	}{
		"not in the whitelist": {
			reply:   string(readFile(t, "testdata/mntr_notinwhitelist.txt")),
			wantErr: "mntr is not executed because it is not in the whitelist.",
		},
		"not serving requests": {
			reply:   "This ZooKeeper instance is not currently serving requests\n",
			wantErr: "This ZooKeeper instance is not currently serving requests",
		},
		"no reply":              {reply: "", wantErr: "no statistics"},
		"no charted statistics": {reply: "zk_version\t3.9.3\n", wantErr: "no statistics"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.reply)
			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, samples(c))
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		listener := listen(t)
		require.NoError(t, listener.Close())
		c := New()
		c.Address = listener.Addr().String()
		require.NoError(t, c.Init(t.Context()))
		assert.ErrorContains(t, c.Check(t.Context()), "read the ZooKeeper statistics")
	})

	t.Run("canceled", func(t *testing.T) {
		c := newTestCollector(t, string(readFile(t, "testdata/v3.9/mntr.txt")))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
		assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	})

	t.Run("canceled during the read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := New()
		c.Address = serve(t, listen(t), func(net.Conn) { cancel() })
		require.NoError(t, c.Init(t.Context()))
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	})
}

// serverSamples adds the states of the server to its values, with only the given one active.
func serverSamples(state string, values map[string]float64) map[string]float64 {
	out := map[string]float64{
		"zk_server_state=leader":     0,
		"zk_server_state=follower":   0,
		"zk_server_state=observer":   0,
		"zk_server_state=standalone": 0,
	}
	if state != "" {
		out["zk_server_state="+state] = 1
	}
	for name, value := range values {
		out[name] = value
	}
	return out
}

// samples returns the values by metric name. The name of a state is "metric=state".
func samples(c *Collector) map[string]float64 {
	out := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(
		func(name string, labels metrix.LabelView, value float64) {
			if state, ok := labels.Get(name); ok {
				name += "=" + state
			}
			out[name] = value
		})
	return out
}

func newTestCollector(t *testing.T, reply string) *Collector {
	t.Helper()
	c := New()
	c.Address = serveMntr(t, listen(t), reply)
	c.Timeout = confopt.Duration(30 * time.Second) // for slow machines
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// serveMntr sends the reply to each connection that sends the mntr command and closes it, like ZooKeeper.
func serveMntr(t *testing.T, listener net.Listener, reply string) string {
	t.Helper()
	return serve(t, listener, func(conn net.Conn) {
		command := make([]byte, 4)
		if _, err := io.ReadFull(conn, command); err == nil && string(command) == "mntr" {
			_, _ = io.WriteString(conn, reply)
		}
	})
}

// serve calls handle for each connection, and then closes it.
func serve(t *testing.T, listener net.Listener, handle func(net.Conn)) string {
	t.Helper()
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				handle(conn)
			}()
		}
	}()

	return listener.Addr().String()
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	return listener
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
