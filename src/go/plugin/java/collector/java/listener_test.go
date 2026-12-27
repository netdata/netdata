// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListenerSharesConnectionsBetweenAccounts(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer inner.Close()
	var account uint32
	var refusal error
	listener := newAccountListener(inner, func(*net.TCPConn) (uint32, error) { return account, refusal })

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

func TestListenerClosesRefusedConnections(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	refusals := []error{errors.New("no owner"), nil}
	listener := newAccountListener(inner, func(*net.TCPConn) (uint32, error) {
		err := refusals[0]
		refusals = refusals[1:]
		return testAccount, err
	})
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
