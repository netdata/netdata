// SPDX-License-Identifier: GPL-3.0-or-later

package peertest

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFreeAddrBeforePeersStart(t *testing.T) {
	// Configure all the peers before binding any of their sockets, as the HA tests do.
	var addrs [32]string
	for i := range addrs {
		addrs[i] = FreeAddr(t)
	}
	for _, addr := range addrs {
		tcp, err := net.Listen("tcp4", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = tcp.Close() })
		udp, err := net.ListenPacket("udp4", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = udp.Close() })
	}
}
