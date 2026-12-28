// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"bufio"
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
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
		config  Config
		wantErr string
	}{
		"default config": {
			config: New().Config,
		},
		"empty address": {
			wantErr: "config validation: address is not set",
		},
		"invalid user pattern": {
			config: Config{
				Address: "127.0.0.1:7505",
				PerUserStats: matcher.SimpleExpr{
					Includes: []string{"~ ["},
				},
			},
			wantErr: `per_user_stats: parse matcher "~ [" error`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = tc.config
			err := c.Init(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.wantErr)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		server  *managementServer
		timeout time.Duration
		wantErr string
	}{
		"OpenVPN": {
			server: &managementServer{
				replies: map[string]string{
					"version": string(readFile(t, "testdata/version-2.6.txt")),
				},
			},
		},
		"development version": {
			server: &managementServer{
				replies: map[string]string{
					"version": "OpenVPN Version: OpenVPN 2.8_git x86_64-pc-linux-gnu\nManagement Version: 7\nEND\n",
				},
			},
		},
		"another service": {
			server: &managementServer{
				greeting: "SSH-2.0-OpenSSH_10.0\n",
			},
			wantErr: "version: unexpected reply: SSH-2.0-OpenSSH_10.0",
		},
		"password": {
			server: &managementServer{
				greeting: "ENTER PASSWORD:",
				replies:  map[string]string{"version": "ENTER PASSWORD:"},
			},
			timeout: time.Second,
			wantErr: "version: the management interface requires a password, which Netdata does not support",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.server)
			if tc.timeout > 0 {
				c.Timeout = confopt.Duration(tc.timeout)
			}
			err := c.Check(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.wantErr)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		selector matcher.SimpleExpr
		status   string
		want     map[string]float64
	}{
		"without a user selector": {
			want: map[string]float64{},
		},
		"OpenVPN 2.3": {
			selector: allUsers,
			status:   string(readFile(t, "testdata/status-2.3.txt")),
			want: map[string]float64{
				`user_bytes_received{username="pepe"}`:  6043,
				`user_bytes_sent{username="pepe"}`:      5661,
				`user_connection_time{username="pepe"}`: 1,
			},
		},
		"OpenVPN 2.4": {
			selector: allUsers,
			status:   string(readFile(t, "testdata/status-2.4.txt")),
			want: map[string]float64{
				`user_bytes_received{username="john.doe@example.com"}`:  3198,
				`user_bytes_sent{username="john.doe@example.com"}`:      3225,
				`user_connection_time{username="john.doe@example.com"}`: 82,
				`user_bytes_received{username="Jane Q Public"}`:         3156,
				`user_bytes_sent{username="Jane Q Public"}`:             3225,
				`user_connection_time{username="Jane Q Public"}`:        81,
				`user_bytes_received{username="cert-only"}`:             3161,
				`user_bytes_sent{username="cert-only"}`:                 3213,
				`user_connection_time{username="cert-only"}`:            82,
			},
		},
		"OpenVPN 2.6 with IPv6 addresses": {
			selector: allUsers,
			status:   string(readFile(t, "testdata/status-2.6.txt")),
			want: map[string]float64{
				`user_bytes_received{username="john.doe@example.com"}`:  4060,
				`user_bytes_sent{username="john.doe@example.com"}`:      4207,
				`user_connection_time{username="john.doe@example.com"}`: 5,
				`user_bytes_received{username="Jane Q Public"}`:         4059,
				`user_bytes_sent{username="Jane Q Public"}`:             4207,
				`user_connection_time{username="Jane Q Public"}`:        5,
				`user_bytes_received{username="cert-only"}`:             4039,
				`user_bytes_sent{username="cert-only"}`:                 4207,
				`user_connection_time{username="cert-only"}`:            4,
			},
		},
		"OpenVPN 2.7": {
			selector: matcher.SimpleExpr{
				Includes: []string{"* john.*", "* cert-*"},
				Excludes: []string{"= cert-only"},
			},
			status: string(readFile(t, "testdata/status-2.7.txt")),
			want: map[string]float64{
				`user_bytes_received{username="john.doe@example.com"}`:  4102,
				`user_bytes_sent{username="john.doe@example.com"}`:      4217,
				`user_connection_time{username="john.doe@example.com"}`: 15,
			},
		},
		"client without a name yet": {
			selector: allUsers,
			status:   statusReply(clientRow("UNDEF", "UNDEF", 10, 20), clientRow("cn", "alice", 30, 40)),
			want: map[string]float64{
				`user_bytes_received{username="alice"}`:  30,
				`user_bytes_sent{username="alice"}`:      40,
				`user_connection_time{username="alice"}`: 100,
			},
		},
		"many real-time messages before the reply": {
			selector: allUsers,
			status:   strings.Repeat(">CLIENT:ENV,name=value\n", 1000) + statusReply(clientRow("cn", "alice", 30, 40)),
			want: map[string]float64{
				`user_bytes_received{username="alice"}`:  30,
				`user_bytes_sent{username="alice"}`:      40,
				`user_connection_time{username="alice"}`: 100,
			},
		},
		"username that ends like the reply": {
			selector: allUsers,
			status:   statusReply(clientRow("cn", "BACKEND", 10, 20), clientRow("cn", "alice", 30, 40)),
			want: map[string]float64{
				`user_bytes_received{username="BACKEND"}`:  10,
				`user_bytes_sent{username="BACKEND"}`:      20,
				`user_connection_time{username="BACKEND"}`: 100,
				`user_bytes_received{username="alice"}`:    30,
				`user_bytes_sent{username="alice"}`:        40,
				`user_connection_time{username="alice"}`:   100,
			},
		},
		"two sessions of one user": {
			selector: allUsers,
			status:   statusReply(clientRow("cn", "alice", 10, 20), clientRow("cn", "alice", 30, 40)),
			want: map[string]float64{
				`user_bytes_received{username="alice"}`:  30,
				`user_bytes_sent{username="alice"}`:      40,
				`user_connection_time{username="alice"}`: 100,
			},
		},
		"client mode": {
			selector: allUsers,
			status:   "OpenVPN STATISTICS\nUpdated,2026-12-24 19:16:50\nTUN/TAP read bytes,0\nEND\n",
			want:     map[string]float64{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := &managementServer{
				replies: map[string]string{
					"load-stats": loadStatsReply,
					"status 3":   tc.status,
				},
			}
			c := newTestCollector(t, server)
			c.PerUserStats = tc.selector
			require.NoError(t, c.Init(t.Context()))

			tc.want["active_clients"] = 3
			tc.want["bytes_in"] = 28745
			tc.want["bytes_out"] = 29877

			var charts collecttest.ChartCoverageExpectation
			if len(tc.want) == 3 {
				charts.ExcludeContextPatterns = []string{"openvpn.user_*"}
			}

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			collecttest.AssertChartCoverage(t, c, charts)
			assert.EqualValues(t, 1, server.connections.Load(), "connections per collection")
		})
	}
}

func TestCollector_FailedCommand(t *testing.T) {
	valid := map[string]string{
		"load-stats": loadStatsReply,
		"status 3":   statusReply(clientRow("cn", "alice", 10, 20)),
	}

	for name, tc := range map[string]struct {
		cmd     string
		reply   string
		closed  bool // the server closes the connection after the reply
		wantErr string
	}{
		"load-stats rejected": {
			cmd:     "load-stats",
			reply:   "ERROR: unknown command, enter 'help' for more options\n",
			wantErr: "load-stats: unexpected reply: ERROR: unknown command",
		},
		"load-stats has another format": {
			cmd:     "load-stats",
			reply:   "SUCCESS: nclients=3\n",
			wantErr: "load-stats: unexpected reply: SUCCESS: nclients=3",
		},
		"load-stats value too large": {
			cmd:     "load-stats",
			reply:   "SUCCESS: nclients=3,bytesin=99999999999999999999,bytesout=1\n",
			wantErr: "load-stats: strconv.ParseInt",
		},
		"load-stats without a reply": {
			cmd:     "load-stats",
			closed:  true,
			wantErr: "load-stats: the connection closed before the end of the reply",
		},
		"status rejected": {
			cmd:     "status 3",
			reply:   "ERROR: The 'status' command is not supported by the current daemon mode\n",
			wantErr: "status 3: unexpected reply: ERROR: The 'status' command is not supported",
		},
		"status cut": {
			cmd:     "status 3",
			reply:   strings.TrimSuffix(valid["status 3"], "END\n"),
			closed:  true,
			wantErr: "status 3: the connection closed before the end of the reply",
		},
		"status without a needed column": {
			cmd:     "status 3",
			reply:   strings.Replace(valid["status 3"], "Username", "Login", 1),
			wantErr: `status 3: client list: no column "Username"`,
		},
		"status without a header": {
			cmd:     "status 3",
			reply:   clientRow("cn", "alice", 10, 20) + "\nEND\n",
			wantErr: "status 3: client list: no header",
		},
		"status row without a field": {
			cmd:     "status 3",
			reply:   strings.Replace(valid["status 3"], "\talice", "", 1),
			wantErr: "status 3: client list: 8 fields in a row, expected 9",
		},
		"status value invalid": {
			cmd:     "status 3",
			reply:   strings.Replace(valid["status 3"], "\t20\t", "\tmany\t", 1),
			wantErr: "status 3: client list: strconv.ParseInt",
		},
		"status time invalid": {
			cmd:     "status 3",
			reply:   strings.Replace(valid["status 3"], "1100\n", "now\n", 1),
			wantErr: "status 3: server time: strconv.ParseInt",
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := &managementServer{
				replies: maps.Clone(valid),
			}
			c := newTestCollector(t, server)
			c.PerUserStats = allUsers
			require.NoError(t, c.Init(t.Context()))

			want, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			server.setReply(tc.cmd, tc.reply, tc.closed)
			_, err = collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, tc.wantErr)

			server.setReply(tc.cmd, valid[tc.cmd], false)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestCollector_ConnectionRefused(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, listener.Close())

	c := New()
	c.Address = listener.Addr().String()
	require.NoError(t, c.Init(t.Context()))

	const wantErr = "connect to the OpenVPN management interface: "
	assert.ErrorContains(t, c.Check(t.Context()), wantErr)
	_, err = collecttest.CollectScalarSeries(c)
	assert.ErrorContains(t, err, wantErr)
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, &managementServer{
		replies: map[string]string{"load-stats": loadStatsReply},
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

var allUsers = matcher.SimpleExpr{
	Includes: []string{"* *"},
}

const loadStatsReply = "SUCCESS: nclients=3,bytesin=28745,bytesout=29877\n"

// statusReply has the columns of OpenVPN 2.3. The time of the server is 1100.
func statusReply(rows ...string) string {
	return "TITLE\tOpenVPN 2.3.18\n" +
		"TIME\tThu Jan  1 00:18:20 1970\t1100\n" +
		"HEADER\tCLIENT_LIST\tCommon Name\tReal Address\tVirtual Address\tBytes Received\tBytes Sent" +
		"\tConnected Since\tConnected Since (time_t)\tUsername\n" +
		strings.Join(rows, "\n") + "\n" +
		"END\n"
}

// clientRow is a client that connected 100 seconds before the time of statusReply.
func clientRow(commonName, username string, received, sent int) string {
	return fmt.Sprintf("CLIENT_LIST\t%s\t192.0.2.1:1194\t10.8.0.2\t%d\t%d\tThu Jan  1 00:16:40 1970\t1000\t%s",
		commonName, received, sent, username)
}

// newTestCollector starts the server and returns an initialized collector for it.
func newTestCollector(t *testing.T, server *managementServer) *Collector {
	t.Helper()
	c := New()
	c.Address = server.start(t)
	c.Timeout = confopt.Duration(5 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	return c
}

// managementServer plays the management interface of OpenVPN: one client at a time, and a reply for each command.
type managementServer struct {
	greeting    string // the greeting of OpenVPN if empty
	connections atomic.Int32

	mu         sync.Mutex
	replies    map[string]string
	closeAfter string // the command after which the server closes the connection
}

func (s *managementServer) setReply(cmd, reply string, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replies[cmd] = reply
	s.closeAfter = ""
	if closed {
		s.closeAfter = cmd
	}
}

func (s *managementServer) reply(cmd string) (reply string, closed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	reply, ok := s.replies[cmd]
	return reply, !ok || cmd == s.closeAfter
}

func (s *managementServer) start(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.connections.Add(1)
			s.serve(conn)
			_ = conn.Close()
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		wg.Wait()
	})
	return listener.Addr().String()
}

func (s *managementServer) serve(conn net.Conn) {
	greeting := s.greeting
	if greeting == "" {
		greeting = ">INFO:OpenVPN Management Interface Version 5 -- type 'help' for more info\n"
	}
	write := func(text string) {
		_, _ = conn.Write([]byte(strings.ReplaceAll(text, "\n", "\r\n")))
	}

	write(greeting)
	for commands := bufio.NewScanner(conn); commands.Scan(); {
		reply, closed := s.reply(commands.Text())
		write(reply)
		if closed {
			return
		}
	}
}
