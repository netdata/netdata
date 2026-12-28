// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"bufio"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogindClient_ReadsSessionsAndUsers(t *testing.T) {
	bus := startFakeBus(t, fakeBusConfig{})
	c := New()
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, oneUserCounts(), got)

	bus.dropConnections()
	require.Eventually(t, func() bool { return !c.conn.Connected() }, 5*time.Second, time.Millisecond)
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, oneUserCounts(), got)
}

func TestLogindClient_StopsWaitingForSilentBus(t *testing.T) {
	tests := map[string]struct {
		bus     fakeBusConfig
		timeout time.Duration
		cancel  time.Duration
		wantErr error
	}{
		"timeout while signing in": {
			fakeBusConfig{silentAuth: true},
			50 * time.Millisecond,
			time.Minute,
			context.DeadlineExceeded,
		},
		"timeout after signing in": {
			fakeBusConfig{silentCalls: true},
			50 * time.Millisecond,
			time.Minute,
			context.DeadlineExceeded,
		},
		"job stops while signing in": {
			fakeBusConfig{silentAuth: true},
			time.Minute,
			50 * time.Millisecond,
			context.Canceled,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			startFakeBus(t, test.bus)
			c := New()
			c.Timeout = confopt.Duration(test.timeout)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			time.AfterFunc(test.cancel, cancel)

			result := make(chan error, 1)
			go func() { result <- c.Check(ctx) }()

			select {
			case err := <-result:
				assert.ErrorIs(t, err, test.wantErr)
				assert.ErrorContains(t, err, "connect to logind")
			case <-time.After(10 * time.Second):
				t.Fatal("still waiting for the bus")
			}
		})
	}
}

type fakeBusConfig struct {
	silentAuth  bool // accept connections, but answer nothing
	silentCalls bool // accept the sign-in, but answer no calls
}

// fakeBus is the system bus of one test, with a logind that has one session and one user.
type fakeBus struct {
	fakeBusConfig

	mu    sync.Mutex
	conns []net.Conn
}

func startFakeBus(t *testing.T, cfg fakeBusConfig) *fakeBus {
	t.Helper()

	path := filepath.Join(t.TempDir(), "bus")
	ln, err := net.Listen("unix", path)
	require.NoError(t, err)
	t.Setenv("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+path)

	bus := &fakeBus{fakeBusConfig: cfg}
	t.Cleanup(func() {
		_ = ln.Close()
		bus.dropConnections()
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			bus.mu.Lock()
			bus.conns = append(bus.conns, conn)
			bus.mu.Unlock()
			go bus.serve(conn)
		}
	}()
	return bus
}

func (b *fakeBus) dropConnections() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, conn := range b.conns {
		_ = conn.Close()
	}
	b.conns = nil
}

func (b *fakeBus) serve(conn net.Conn) {
	r := bufio.NewReader(conn)
	if b.silentAuth || !authenticate(conn, r) || b.silentCalls {
		return
	}
	for {
		call, err := dbus.DecodeMessage(r)
		if err != nil {
			return
		}
		if err := answer(call).EncodeTo(conn, binary.LittleEndian); err != nil {
			return
		}
	}
}

// authenticate is the server side of https://dbus.freedesktop.org/doc/dbus-specification.html#auth-protocol.
func authenticate(conn net.Conn, r *bufio.Reader) bool {
	replies := map[string]string{
		"\x00AUTH":          "REJECTED EXTERNAL",
		"AUTH EXTERNAL":     "DATA",
		"DATA":              "OK 0123456789abcdef0123456789abcdef",
		"NEGOTIATE_UNIX_FD": "ERROR",
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return false
		}
		line = strings.TrimSpace(line)
		if line == "BEGIN" {
			return true
		}
		if strings.HasPrefix(line, "DATA ") {
			line = "DATA"
		}
		if _, err := conn.Write([]byte(replies[line] + "\r\n")); err != nil {
			return false
		}
	}
}

func answer(call *dbus.Message) *dbus.Message {
	type session struct {
		ID   string
		UID  uint32
		User string
		Seat string
		Path dbus.ObjectPath
	}
	type user struct {
		UID  uint32
		Name string
		Path dbus.ObjectPath
	}
	const (
		managerPath = "/org/freedesktop/login1"
		sessionPath = managerPath + "/session/_31"
		userPath    = managerPath + "/user/_1000"
	)

	request := fmt.Sprint(
		call.Headers[dbus.FieldPath].Value(), " ",
		call.Headers[dbus.FieldInterface].Value(), " ",
		call.Headers[dbus.FieldMember].Value(),
	)
	for _, arg := range call.Body {
		request += fmt.Sprint(" ", arg)
	}

	reply := &dbus.Message{
		Type:    dbus.TypeMethodReply,
		Headers: map[dbus.HeaderField]dbus.Variant{dbus.FieldReplySerial: dbus.MakeVariant(call.Serial())},
	}

	switch request {
	case "/org/freedesktop/DBus org.freedesktop.DBus Hello":
		reply.Body = []any{":1.1"}
	case managerPath + " org.freedesktop.login1.Manager ListSessions":
		reply.Body = []any{[]session{{"1", 1000, "test", "", sessionPath}}}
	case managerPath + " org.freedesktop.login1.Manager ListUsers":
		reply.Body = []any{[]user{{1000, "test", userPath}}}
	case sessionPath + " org.freedesktop.DBus.Properties GetAll org.freedesktop.login1.Session":
		reply.Body = []any{sessionProps(true, "tty", "active")}
	case userPath + " org.freedesktop.DBus.Properties Get org.freedesktop.login1.User State":
		reply.Body = []any{dbus.MakeVariant("active")}
	default:
		reply.Type = dbus.TypeError
		reply.Headers[dbus.FieldErrorName] = dbus.MakeVariant("org.freedesktop.DBus.Error.UnknownMethod")
		reply.Body = []any{"unexpected request: " + request}
	}
	reply.Headers[dbus.FieldSignature] = dbus.MakeVariant(dbus.SignatureOf(reply.Body...))
	return reply
}
