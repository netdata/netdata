// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testReport = "APC      : 001,017,0427\nSTATUS   : ONLINE\nEND APC  : 2024-09-07 19:26:34 +0300\n"

func TestNISClient_Status(t *testing.T) {
	tests := map[string]struct {
		answer nisAnswer
	}{
		"server keeps the connection open": {
			answer: answerReport,
		},
		// apcupsd closes a connection that waits more than 15 s for the next request.
		"server closes the connection after answering": {
			answer: answerReportThenClose,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			srv := startNISServer(t, func(int) nisAnswer { return tc.answer })
			client := newTestNISClient(srv.addr)

			for range 2 {
				resp, err := client.status()
				require.NoError(t, err)
				assert.Equal(t, testReport, string(resp))
			}

			assert.Equal(t, nisServerLog{
				connections: 2,
				commands:    []string{"status", "status"},
			}, srv.log())
		})
	}
}

func TestNISClient_StatusFailures(t *testing.T) {
	tests := map[string]struct {
		answer      nisAnswer
		wantTimeout bool
	}{
		"connection closed": {
			answer: answerClose,
		},
		"truncated message": {
			answer: answerTruncated,
		},
		"no answer": {
			answer:      answerNothing,
			wantTimeout: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			// The first connection fails, the next one answers.
			srv := startNISServer(t, func(conn int) nisAnswer {
				if conn == 1 {
					return tc.answer
				}
				return answerReport
			})
			client := newTestNISClient(srv.addr)

			_, err := client.status()
			require.ErrorContains(t, err, "request apcupsd status")
			var netErr net.Error
			assert.Equal(t, tc.wantTimeout, errors.As(err, &netErr) && netErr.Timeout())

			resp, err := client.status()
			require.NoError(t, err)
			assert.Equal(t, testReport, string(resp))
			assert.Equal(t, nisServerLog{
				connections: 2,
				commands:    []string{"status", "status"},
			}, srv.log())
		})
	}
}

func TestNISClient_ConnectFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := ln.Addr().String()
	require.NoError(t, ln.Close())

	client := newTestNISClient(addr)
	_, err = client.status()
	require.ErrorContains(t, err, "connect to apcupsd")
}

func newTestNISClient(addr string) apcupsdClient {
	return newNISClient(Config{
		Address: addr,
		Timeout: confopt.Duration(200 * time.Millisecond),
	})
}

type nisAnswer int

const (
	answerReport          nisAnswer = iota // each line of testReport in its own message, then an empty message
	answerReportThenClose                  // answerReport, then close the connection
	answerClose                            // close the connection
	answerTruncated                        // a message shorter than its length, then close
	answerNothing                          // keep the connection open without an answer
)

type nisServerLog struct {
	connections int
	commands    []string
}

// nisServer is a fake apcupsd network information server. answer picks how it answers the requests of each
// connection, numbered from 1.
type nisServer struct {
	addr   string
	answer func(conn int) nisAnswer

	mu    sync.Mutex
	state nisServerLog
	conns []net.Conn
}

func startNISServer(t *testing.T, answer func(conn int) nisAnswer) *nisServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	srv := &nisServer{
		addr:   ln.Addr().String(),
		answer: answer,
	}
	var accepting, serving sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		accepting.Wait()
		// Close the connections a client left open, so a failing test does not hang here.
		srv.mu.Lock()
		for _, conn := range srv.conns {
			_ = conn.Close()
		}
		srv.mu.Unlock()
		serving.Wait()
	})

	accepting.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			srv.mu.Lock()
			srv.state.connections++
			id := srv.state.connections
			srv.conns = append(srv.conns, conn)
			srv.mu.Unlock()
			serving.Go(func() { srv.serve(conn, srv.answer(id)) })
		}
	})

	return srv
}

func (s *nisServer) serve(conn net.Conn, answer nisAnswer) {
	defer func() { _ = conn.Close() }()

	for {
		header := make([]byte, 2)
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		cmd := make([]byte, binary.BigEndian.Uint16(header))
		if _, err := io.ReadFull(conn, cmd); err != nil {
			return
		}
		s.mu.Lock()
		s.state.commands = append(s.state.commands, string(cmd))
		s.mu.Unlock()

		switch answer {
		case answerClose:
			return
		case answerTruncated:
			_, _ = conn.Write([]byte{0, 10, 'S', 'T'})
			return
		case answerNothing:
			_, _ = io.Copy(io.Discard, conn) // until the client closes
			return
		}

		var reply []byte
		for line := range strings.Lines(testReport) {
			reply = binary.BigEndian.AppendUint16(reply, uint16(len(line)))
			reply = append(reply, line...)
		}
		reply = binary.BigEndian.AppendUint16(reply, 0)
		if _, err := conn.Write(reply); err != nil {
			return
		}
		if answer == answerReportThenClose {
			return
		}
	}
}

func (s *nisServer) log() nisServerLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nisServerLog{
		connections: s.state.connections,
		commands:    append([]string(nil), s.state.commands...),
	}
}
