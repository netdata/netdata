// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		address string
		wantErr bool
	}{
		"defaults":   {address: New().Address},
		"no address": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			if tc.wantErr {
				assert.Error(t, c.Init(t.Context()))
			} else {
				assert.NoError(t, c.Init(t.Context()))
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	srv := newTestServer(t, string(readFile(t, "testdata/stats.txt")))
	c := newTestCollector(t, srv.address)

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"available_bytes":      67108831,
		"bytes":                33,
		"bytes_read":           108662,
		"bytes_written":        9761348,
		"cas_badval":           0,
		"cas_hits":             0,
		"cas_misses":           0,
		"cmd_get":              1,
		"cmd_set":              1,
		"cmd_touch":            0,
		"curr_connections":     3,
		"curr_items":           0,
		"decr_hits":            0,
		"decr_misses":          0,
		"delete_hits":          0,
		"delete_misses":        0,
		"evictions":            0,
		"get_hits":             0,
		"get_misses":           1,
		"incr_hits":            0,
		"incr_misses":          0,
		"reclaimed":            1,
		"rejected_connections": 0,
		"total_connections":    39,
		"total_items":          1,
		"touch_hits":           0,
		"touch_misses":         0,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	assert.EqualValues(t, 1, srv.connections.Load())
}

func TestCollector_AvailableMemory(t *testing.T) {
	for name, tc := range map[string]struct {
		stats []string
		want  map[string]float64
	}{
		"empty cache": {
			stats: []string{"bytes 0", "limit_maxbytes 500"},
			want:  map[string]float64{"bytes": 0, "available_bytes": 500},
		},
		"full cache": {
			stats: []string{"bytes 500", "limit_maxbytes 500"},
			want:  map[string]float64{"bytes": 500, "available_bytes": 0},
		},
		// The used bytes include the items on flash.
		"flash storage": {
			stats: []string{"extstore_limit_maxbytes 9000", "limit_maxbytes 500", "bytes 1200"},
			want:  map[string]float64{"bytes": 1200},
		},
		"no limit": {
			stats: []string{"bytes 72"},
			want:  map[string]float64{"bytes": 72},
		},
		"no used bytes": {
			stats: []string{"limit_maxbytes 500", "curr_items 3"},
			want:  map[string]float64{"curr_items": 3},
		},
		// More than an int64 holds.
		"invalid used bytes": {
			stats: []string{"limit_maxbytes 500", "bytes 18446744073709551615", "curr_items 3"},
			want:  map[string]float64{"curr_items": 3},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, newTestServer(t, statsReply(tc.stats...)).address)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCollector_FailedQuery(t *testing.T) {
	for name, tc := range map[string]struct {
		reply   string
		wantErr string
	}{
		"authentication required": {
			reply:   "CLIENT_ERROR unauthenticated\r\n",
			wantErr: `command 'stats': unexpected reply: "CLIENT_ERROR unauthenticated"`,
		},
		"connection limit": {
			reply:   "ERROR Too many open connections\r\n",
			wantErr: `command 'stats': unexpected reply: "ERROR Too many open connections"`,
		},
		"another server": {
			reply:   "HTTP/1.1 400 Bad Request\r\n\r\n",
			wantErr: `command 'stats': unexpected reply: "HTTP/1.1 400 Bad Request"`,
		},
		"no reply": {
			wantErr: "command 'stats': connection closed before the end of the reply",
		},
		"incomplete reply": {
			reply:   "STAT bytes 42\r\nSTAT curr_",
			wantErr: "command 'stats': connection closed before the end of the reply",
		},
		"no known statistics": {
			reply:   statsReply("uptime 5028", "version 1.6.24"),
			wantErr: "command 'stats': the reply has none of the statistics",
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := newTestServer(t, tc.reply)
			c := newTestCollector(t, srv.address)

			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, c.MetricStore().Read().HostScopes())

			// Each failed query closed its connection, and the next one works again.
			srv.setReply(statsReply("curr_items 8"))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{"curr_items": 8}, got)
			assert.EqualValues(t, 3, srv.connections.Load())
		})
	}
}

func TestCollector_FailedConnection(t *testing.T) {
	c := newTestCollector(t, unusedAddress(t))
	assert.ErrorContains(t, c.Check(t.Context()), "connect to Memcached")
	assert.ErrorContains(t, c.Collect(t.Context()), "connect to Memcached")
}

func TestCollector_Canceled(t *testing.T) {
	t.Run("before the query", func(t *testing.T) {
		srv := newTestServer(t, statsReply("curr_items 8"))
		c := newTestCollector(t, srv.address)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
		assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
		assert.Zero(t, srv.connections.Load())
	})

	for name, reply := range map[string]string{
		"during a query that completes": statsReply("curr_items 8"),
		"during a query that fails":     "",
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			srv := newTestServer(t, reply)
			srv.onCommand = cancel
			c := newTestCollector(t, srv.address)
			assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	srv := newTestServer(t, statsReply("curr_items 8"))
	c := newTestCollector(t, srv.address)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.EqualValues(t, 1, srv.open.Load())

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Eventually(t, func() bool { return srv.open.Load() == 0 }, 5*time.Second, 5*time.Millisecond)
}

func newTestCollector(t *testing.T, address string) *Collector {
	t.Helper()
	c := New()
	c.Address = address
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// testServer sends the reply to each stats command. It closes the connection after a reply without the final END.
type testServer struct {
	address     string
	reply       atomic.Pointer[string]
	connections atomic.Int32 // accepted since the start
	open        atomic.Int32
	onCommand   func() // set it before the first connection
}

func newTestServer(t *testing.T, reply string) *testServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	srv := &testServer{
		address: listener.Addr().String(),
	}
	srv.setReply(reply)

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			srv.connections.Add(1)
			srv.open.Add(1)
			go srv.serve(conn)
		}
	}()

	return srv
}

func (s *testServer) setReply(reply string) {
	s.reply.Store(&reply)
}

func (s *testServer) serve(conn net.Conn) {
	defer s.open.Add(-1)
	defer func() { _ = conn.Close() }()

	for sc := bufio.NewScanner(conn); sc.Scan(); {
		if s.onCommand != nil {
			s.onCommand()
		}
		reply := *s.reply.Load()
		if sc.Text() != "stats" {
			reply = "ERROR\r\n"
		}
		if _, err := io.WriteString(conn, reply); err != nil || !strings.HasSuffix(strings.TrimSpace(reply), "END") {
			return
		}
	}
}

// statsReply returns a complete reply with the given statistics, each a name and a value.
func statsReply(stats ...string) string {
	var sb strings.Builder
	for _, stat := range stats {
		sb.WriteString("STAT " + stat + "\r\n")
	}
	return sb.String() + "END\r\n"
}

func unusedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
