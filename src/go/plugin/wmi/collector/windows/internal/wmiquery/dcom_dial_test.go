// SPDX-License-Identifier: GPL-3.0-or-later

package wmiquery

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDialerPinsTheConfiguredHostAndClosesOnCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var addresses []string
	var peers []net.Conn
	dialer := rpcDialer{
		host: "collector-target.example.test",
		ctx:  ctx,
		dial: func(_ context.Context, _, address string) (net.Conn, error) {
			addresses = append(addresses, address)
			client, peer := net.Pipe()
			peers = append(peers, peer)
			t.Cleanup(func() { _ = peer.Close() })
			return fixedRemoteAddr{
				Conn: client,
			}, nil
		},
	}
	t.Cleanup(dialer.close)

	_, err := dialer.DialContext(ctx, "tcp", "unadvertised.example.test:135")
	require.NoError(t, err)
	_, err = dialer.DialContext(ctx, "tcp", "unadvertised.example.test:49152")
	require.NoError(t, err)
	assert.Equal(t, []string{"collector-target.example.test:135", "192.0.2.1:49152"}, addresses)

	for _, peer := range peers {
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	}
	cancel()
	for _, peer := range peers {
		_, err := peer.Read(make([]byte, 1))
		assert.ErrorContains(t, err, "EOF")
	}
}

type fixedRemoteAddr struct{ net.Conn }

func (fixedRemoteAddr) RemoteAddr() net.Addr {
	return &net.TCPAddr{
		IP:   net.IPv4(192, 0, 2, 1),
		Port: 135,
	}
}
