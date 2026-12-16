// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

// fakeServer answers the commands of the collector over TCP, for the tests of timeouts and retries, which the real
// client handles.
type fakeServer struct {
	address string
	reply   func(command string) string // returns the text of INFO; may block to delay the reply to any command

	connections atomic.Int32 // open now

	mu       sync.Mutex
	commands []string
}

func newFakeServer(t *testing.T, reply func(command string) string) *fakeServer {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	s := &fakeServer{
		address: "redis://" + listener.Addr().String(),
		reply:   reply,
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			s.connections.Add(1)
			go s.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return s
}

func (s *fakeServer) serve(conn net.Conn) {
	defer func() {
		_ = conn.Close()
		s.connections.Add(-1)
	}()
	r := bufio.NewReader(conn)
	for {
		command, err := readCommand(r)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.commands = append(s.commands, command)
		s.mu.Unlock()

		text := s.reply(command)
		var reply string
		switch name, _, _ := strings.Cut(command, " "); name {
		case "info":
			reply = fmt.Sprintf("$%d\r\n%s\r\n", len(text), text)
		case "slowlog":
			reply = "*0\r\n"
		case "ping":
			reply = "+PONG\r\n"
		case "client":
			reply = "+OK\r\n"
		default: // HELLO: the client falls back to the old protocol
			reply = "-ERR unknown command\r\n"
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

// count returns how many times the server received the command.
func (s *fakeServer) count(command string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(slices.DeleteFunc(slices.Clone(s.commands), func(c string) bool { return c != command }))
}

// readCommand reads *2\r\n$4\r\ninfo\r\n$3\r\nall\r\n.
func readCommand(r *bufio.Reader) (string, error) {
	count, err := readLength(r, '*')
	if err != nil {
		return "", err
	}
	args := make([]string, 0, count)
	for range count {
		size, err := readLength(r, '$')
		if err != nil {
			return "", err
		}
		arg := make([]byte, size+len("\r\n"))
		if _, err := io.ReadFull(r, arg); err != nil {
			return "", err
		}
		args = append(args, string(arg[:size]))
	}
	return strings.ToLower(strings.Join(args, " ")), nil
}

func readLength(r *bufio.Reader, kind byte) (int, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, err
	}
	if line[0] != kind {
		return 0, fmt.Errorf("unexpected line %q", line)
	}
	return strconv.Atoi(strings.TrimSpace(line[1:]))
}
