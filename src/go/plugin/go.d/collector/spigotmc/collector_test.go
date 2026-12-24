// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"context"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorcon/rcon"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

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
		address  string
		password string
		wantErr  string
	}{
		"default address": {
			address:  New().Address,
			password: "secret",
		},
		"no address": {
			password: "secret",
			wantErr:  "config validation: address is not set",
		},
		"no password": {
			address: New().Address,
			wantErr: "config validation: password is not set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			c.Password = tc.password
			err := c.Init(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.wantErr)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, server := newTestCollector(t)

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"players":   2,
		"tps_1min":  2000,
		"tps_5min":  1950,
		"tps_15min": 1725,
		"mem_used":  332 * 1024 * 1024,
		"mem_alloc": 392 * 1024 * 1024,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	assert.Equal(t, 1, server.loginCount())
}

func TestCollector_TPSPrecision(t *testing.T) {
	c, server := newTestCollector(t)
	server.setReplies(map[string]string{
		cmdTPS:  strings.NewReplacer("*20.0", "19.99", "19.5", "18.93", "17.25", "0.29").Replace(tpsReply),
		cmdList: listReply,
	})

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 1999.0, got["tps_1min"])
	assert.Equal(t, 1893.0, got["tps_5min"])
	assert.Equal(t, 29.0, got["tps_15min"])
}

func TestCollector_LongListReply(t *testing.T) {
	c, server := newTestCollector(t)
	server.setReplies(map[string]string{
		cmdTPS:  tpsReply,
		cmdList: "There are 600 of a max of 1000 players online: " + strings.Repeat("player_with_16ch, ", 600),
	})

	for range 3 {
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, 600.0, got["players"])
	}
}

func TestCollector_FailedQuery(t *testing.T) {
	for name, tc := range map[string]struct {
		replies map[string]string
		wantErr string
	}{
		"connection closed before the reply to tps": {
			replies: map[string]string{cmdList: listReply},
			wantErr: "command 'tps mem': ",
		},
		"connection closed before the reply to list": {
			replies: map[string]string{cmdTPS: tpsReply},
			wantErr: "command 'list': ",
		},
		"unexpected reply": {
			replies: map[string]string{cmdTPS: "Unknown command.", cmdList: listReply},
			wantErr: "the reply to 'tps mem' has no averages",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, server := newTestCollector(t)
			want, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			server.setReplies(tc.replies)
			_, err = collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, tc.wantErr)

			// The next poll uses a new connection.
			server.setReplies(spigotReplies())
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, 2, server.loginCount())
		})
	}
}

func TestCollector_WrongPassword(t *testing.T) {
	c, _ := newTestCollector(t)
	c.Password = "guess"
	require.NoError(t, c.Init(t.Context()))

	err := c.Check(t.Context())
	require.ErrorIs(t, err, rcon.ErrAuthFailed)
	public, _ := dyncfg.PublicMessage(err)
	assert.Equal(t, "the server rejected the RCON password", public)
}

func TestCollector_ConnectionRefused(t *testing.T) {
	c, server := newTestCollector(t)
	require.NoError(t, server.listener.Close())
	assert.ErrorContains(t, c.Check(t.Context()), "connect to the RCON port: ")
}

func TestCollector_Canceled(t *testing.T) {
	c, server := newTestCollector(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Zero(t, server.loginCount())

	require.NoError(t, c.Check(t.Context()))
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
}

func newTestCollector(t *testing.T) (*Collector, *rconServer) {
	t.Helper()
	server := startRCONServer(t)

	c := New()
	c.Address = server.listener.Addr().String()
	c.Password = server.password
	c.Timeout = confopt.Duration(10 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() {
		c.Cleanup(context.Background())
		c.Cleanup(context.Background())
	})
	return c, server
}

func spigotReplies() map[string]string {
	return map[string]string{cmdTPS: tpsReply, cmdList: listReply}
}

// rconServer plays the RCON port of a Minecraft server. It closes the connection on a command without a reply.
type rconServer struct {
	listener net.Listener
	password string

	mu      sync.Mutex
	replies map[string]string
	logins  int
}

func startRCONServer(t *testing.T) *rconServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	s := &rconServer{
		listener: listener,
		password: "secret",
		replies:  spigotReplies(),
	}
	go s.serve()
	return s
}

func (s *rconServer) setReplies(replies map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies = replies
}

func (s *rconServer) loginCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.logins
}

func (s *rconServer) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go func() {
			defer func() { _ = conn.Close() }()
			s.serveConnection(conn)
		}()
	}
}

func (s *rconServer) serveConnection(conn net.Conn) {
	for {
		var request rcon.Packet
		if _, err := request.ReadFrom(conn); err != nil {
			return
		}

		if request.Type == rcon.SERVERDATA_AUTH {
			id := s.login(request)
			if _, err := rcon.NewPacket(rcon.SERVERDATA_AUTH_RESPONSE, id, "").WriteTo(conn); err != nil {
				return
			}
			continue
		}

		s.mu.Lock()
		reply, ok := s.replies[request.Body()]
		s.mu.Unlock()
		if !ok {
			return
		}
		if err := s.sendReply(conn, request.ID, reply); err != nil {
			return
		}
	}
}

// sendReply splits a long reply into packets, as Minecraft does.
func (s *rconServer) sendReply(conn net.Conn, id int32, reply string) error {
	for {
		size := min(len(reply), 4096)
		if _, err := rcon.NewPacket(rcon.SERVERDATA_RESPONSE_VALUE, id, reply[:size]).WriteTo(conn); err != nil {
			return err
		}
		if reply = reply[size:]; reply == "" {
			return nil
		}
	}
}

// login returns the ID of the answer: -1 reports a wrong password.
func (s *rconServer) login(request rcon.Packet) int32 {
	if request.Body() != s.password {
		return -1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logins++
	return request.ID
}
