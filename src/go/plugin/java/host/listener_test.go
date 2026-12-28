// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
)

func TestListenerSharesConnectionsBetweenAccounts(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer inner.Close()
	var account uint32
	var refusal error
	lookup := func(*net.TCPConn) (uint32, error) { return account, refusal }
	listener := newAccountListener(inner, lookup, func(account uint32) bool { return account < 2000 })

	// connect returns the accepted connection, or nil for a refused one.
	connect := func() net.Conn {
		t.Helper()
		client, err := net.Dial("tcp4", inner.Addr().String())
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		conn, err := inner.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return listener.admit(conn)
	}
	fill := func(count int) (conns []net.Conn) {
		t.Helper()
		for range count {
			conn := connect()
			require.NotNil(t, conn)
			conns = append(conns, conn)
		}
		return conns
	}
	account = 2000
	require.Nil(t, connect(), "only accounts with a monitored JVM need the receiver")
	account = 1001
	first := fill(maxAccountConns)
	require.Nil(t, connect(), "one account must leave room for others")
	account = 1002
	fill(maxReceiverConns - maxAccountConns)
	account = 1003
	require.Nil(t, connect())

	// Closing twice must release only one place.
	require.NoError(t, first[0].Close())
	_ = first[0].Close()
	fill(1)
	require.Nil(t, connect())
	require.NoError(t, first[1].Close())
	refusal = errors.New("no owner")
	require.Nil(t, connect())
	assert.Equal(t, maxReceiverConns-1, listener.total)
}

// Many accounts together must not take the places of the monitored JVMs. No list
// has run yet.
func TestReceiverHasRoomOnlyForMonitoredAccounts(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	other := fakeproc.JVM(fakeproc.PID+1, fakehost.Account+1, fakehost.Application)
	f.Proc.Add(other)
	exited := fakeproc.JVM(fakeproc.PID+2, fakehost.Account+2, fakehost.Application)
	f.Mark(exited.ID)
	assert.True(t, h.ownsMarkedJVM(fakehost.Account))
	assert.False(t, h.ownsMarkedJVM(fakehost.Account+1), "a JVM without marker")
	assert.False(t, h.ownsMarkedJVM(fakehost.Account+2), "an exited JVM")

	f.Mark(other.ID)
	assert.True(t, h.ownsMarkedJVM(fakehost.Account+1))
	h.sys.MarkerDir = f.Proc.Dir + "/uptime"
	assert.False(t, h.ownsMarkedJVM(fakehost.Account), "unreadable markers")
}

func TestRunClosesConnectionsOfOtherAccounts(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	f.Account = fakehost.Account + 1
	register(t, h, everything)
	conn, err := net.Dial("tcp4", f.Address())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
	reply, err := io.ReadAll(conn)
	assert.Empty(t, reply, "the server must not see the request")
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
}

func TestListenerClosesRefusedConnections(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	refusals := []error{errors.New("no owner"), nil}
	listener := newAccountListener(inner, func(*net.TCPConn) (uint32, error) {
		err := refusals[0]
		refusals = refusals[1:]
		return fakehost.Account, err
	}, func(uint32) bool { return true })
	defer listener.Close()
	var clients []net.Conn
	for range refusals {
		client, err := net.Dial("tcp4", inner.Addr().String())
		require.NoError(t, err)
		defer client.Close()
		clients = append(clients, client)
	}
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	assert.Equal(t, clients[1].LocalAddr().String(), conn.RemoteAddr().String())
	require.NoError(t, clients[0].SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = clients[0].Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}
