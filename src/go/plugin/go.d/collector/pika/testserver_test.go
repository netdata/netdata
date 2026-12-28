// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// testServer sends the reply to each INFO command. It knows no other commands, like Pika 3.4, which does not know the
// ones that the client sends on a new connection.
type testServer struct {
	address     string
	reply       atomic.Pointer[string]
	connections atomic.Int32 // accepted since the start
	open        atomic.Int32
	onInfo      func() // set it before the first connection
}

func newTestServer(t *testing.T, reply string) *testServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	srv := &testServer{
		address: "redis://" + listener.Addr().String(),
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

// setReply sets the text of INFO, or an error that starts with "-".
func (s *testServer) setReply(reply string) {
	s.reply.Store(&reply)
}

func (s *testServer) serve(conn net.Conn) {
	defer s.open.Add(-1)
	defer func() { _ = conn.Close() }()

	for r := bufio.NewReader(conn); ; {
		command, err := readCommand(r)
		if err != nil {
			return
		}
		reply := "-ERR unknown or unsupported command\r\n"
		if strings.EqualFold(command, "info all") {
			if s.onInfo != nil {
				s.onInfo()
			}
			reply = encodeReply(*s.reply.Load())
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func encodeReply(text string) string {
	if strings.HasPrefix(text, "-") {
		return text + "\r\n"
	}
	text = strings.ReplaceAll(text, "\n", "\r\n")
	return fmt.Sprintf("$%d\r\n%s\r\n", len(text), text)
}

// readCommand reads *2\r\n$4\r\ninfo\r\n$3\r\nall\r\n.
func readCommand(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	count, err := strconv.Atoi(strings.Trim(line, "*\r\n"))
	if err != nil {
		return "", err
	}
	args := make([]string, 0, count)
	for range count {
		if _, err := r.ReadString('\n'); err != nil { // the length
			return "", err
		}
		arg, err := r.ReadString('\n')
		if err != nil {
			return "", err
		}
		args = append(args, strings.TrimSpace(arg))
	}
	return strings.Join(args, " "), nil
}
