// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"bufio"
	"context"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
		address string
		wantErr string
	}{
		"default address": {address: New().Address},
		"empty address":   {wantErr: "config validation: address is not set"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			err := c.Init(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.wantErr)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	// All polls use one connection: a second one would get no reply.
	c := newTestCollector(t, &controlPort{
		connections: [][]string{{
			infoReply("0", "0", "0"),
			infoReply("7685128", "3415634", "1545"),
			infoReply("7685200", "3415700", "1546"),
		}},
	})

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	for _, want := range []map[string]float64{
		{"traffic_read_bytes": 7685128, "traffic_written_bytes": 3415634, "uptime": 1545},
		{"traffic_read_bytes": 7685200, "traffic_written_bytes": 3415700, "uptime": 1546},
	} {
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_FailedQuery(t *testing.T) {
	valid := infoReply("2048", "512", "37")

	for name, tc := range map[string]struct {
		reply   string
		wantErr string
	}{
		"key not supported": {
			reply:   "552 Unrecognized key \"uptime\"\r\n",
			wantErr: `GETINFO: unexpected reply: 552 Unrecognized key "uptime"`,
		},
		"value missing": {
			reply:   strings.Replace(valid, "250-uptime=37\r\n", "", 1),
			wantErr: "GETINFO: no value for uptime",
		},
		"value invalid": {
			reply:   infoReply("2048", "many", "37"),
			wantErr: "GETINFO: value of traffic/written",
		},
		"line unexpected": {
			reply:   "250-version=0.4.9.18\r\n" + valid,
			wantErr: "GETINFO: unexpected line: version=0.4.9.18",
		},
		"connection closed before the reply": {
			reply:   "",
			wantErr: "GETINFO: the connection closed before the end of the reply",
		},
		"connection closed inside the reply": {
			reply:   strings.TrimSuffix(valid, "250 OK\r\n"),
			wantErr: "GETINFO: the connection closed before the end of the reply",
		},
		"connection closed inside the status line": {
			reply:   strings.TrimSuffix(valid, "K\r\n"),
			wantErr: "GETINFO: unexpected reply: 250 O",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// Each failed query closes its connection, and the next poll opens a new one.
			c := newTestCollector(t, &controlPort{
				connections: [][]string{{tc.reply}, {valid, tc.reply}, {valid}},
			})
			require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)

			want, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			_, err = collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, tc.wantErr)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestCollector_Authentication(t *testing.T) {
	const special = `pa"ss\word\"`

	for name, tc := range map[string]struct {
		torPassword string
		jobPassword string
		wantErr     string
		wantPublic  string
	}{
		"not required": {},
		"not required, job has a password": {
			jobPassword: "secret",
		},
		"right password": {
			torPassword: "secret",
			jobPassword: "secret",
		},
		"right password with special characters": {
			torPassword: special,
			jobPassword: special,
		},
		"wrong password": {
			torPassword: "secret",
			jobPassword: "guess",
			wantErr:     "Tor rejected the password: 515 Authentication failed: Password did not match",
			wantPublic:  "Tor rejected the password",
		},
		"no password": {
			torPassword: "secret",
			wantErr: "Tor requires authentication, and the job has no password: " +
				"515 Authentication failed: Password did not match",
			wantPublic: "Tor requires authentication, and the job has no password",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &controlPort{
				password:    tc.torPassword,
				connections: [][]string{{infoReply("2048", "512", "37")}},
			})
			c.Password = tc.jobPassword

			err := c.Check(t.Context())
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tc.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, tc.wantPublic, public)
		})
	}
}

func TestCollector_NotTor(t *testing.T) {
	c := newTestCollector(t, &controlPort{
		greeting: "SSH-2.0-OpenSSH_10.0\r\n",
	})
	err := c.Check(t.Context())
	require.EqualError(t, err, "AUTHENTICATE: unexpected reply: SSH-2.0-OpenSSH_10.0")
	_, public := dyncfg.PublicMessage(err)
	assert.False(t, public)
}

func TestCollector_ConnectionRefused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	require.NoError(t, ln.Close())

	c := New()
	c.Address = ln.Addr().String()
	require.NoError(t, c.Init(t.Context()))
	assert.ErrorContains(t, c.Check(t.Context()), "connect to the Tor control port")
	c.Cleanup(t.Context())
}

func TestCollector_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c := newTestCollector(t, &controlPort{
		connections: [][]string{{infoReply("2048", "512", "37")}},
		onQuery:     cancel,
	})
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func infoReply(read, written, uptime string) string {
	return "250-traffic/read=" + read + "\r\n" +
		"250-traffic/written=" + written + "\r\n" +
		"250-uptime=" + uptime + "\r\n" +
		"250 OK\r\n"
}

func newTestCollector(t *testing.T, port *controlPort) *Collector {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go port.serve(ln)

	c := New()
	c.Address = ln.Addr().String()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() {
		c.Cleanup(context.Background())
		c.Cleanup(context.Background())
	})
	return c
}

// controlPort plays the control port of Tor. It serves one connection after another.
type controlPort struct {
	greeting    string
	password    string     // not required when empty
	connections [][]string // the replies to GETINFO of each connection, which closes after the last one
	onQuery     func()
}

func (p *controlPort) serve(ln net.Listener) {
	for i := 0; ; i++ {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		var replies []string
		if i < len(p.connections) {
			replies = p.connections[i]
		}
		p.serveConnection(conn, replies)
		_ = conn.Close()
	}
}

func (p *controlPort) serveConnection(conn net.Conn, replies []string) {
	send := func(s string) { _, _ = conn.Write([]byte(s)) }
	send(p.greeting)

	sc := bufio.NewScanner(conn)
	if !sc.Scan() {
		return
	}
	password, ok := strings.CutPrefix(sc.Text(), "AUTHENTICATE")
	if !ok {
		send("514 Authentication required.\r\n")
		return
	}
	if p.password != "" && p.password != unquote(strings.TrimPrefix(password, " ")) {
		send("515 Authentication failed: Password did not match\r\n")
		return
	}
	send("250 OK\r\n")

	for _, reply := range replies {
		if !sc.Scan() {
			return
		}
		if p.onQuery != nil {
			p.onQuery()
		}
		if sc.Text() != "GETINFO traffic/read traffic/written uptime" {
			reply = "510 Unrecognized command\r\n"
		}
		send(reply)
	}
}

// unquote reads a password as decode_qstring of Tor does: up to the first quote without a backslash before it.
func unquote(s string) string {
	s, ok := strings.CutPrefix(s, `"`)
	if !ok {
		return ""
	}
	var password strings.Builder
	for i := 0; i < len(s) && s[i] != '"'; i++ {
		if s[i] == '\\' {
			i++
		}
		password.WriteByte(s[i])
	}
	return password.String()
}
