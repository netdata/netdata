// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

// TestSocketUDP needs a guest with loopback up and no other UDP traffic.
func TestSocketUDP(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_UDP") != "1" {
		t.Skip("requires an isolated guest with IPv4 and IPv6 loopback")
	}
	reader, err := socket.Open(false)
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	require.NotImplements(t, (*socket.PIDMapReader)(nil), reader)

	for _, tc := range []struct {
		name         string
		senderFamily int
		recvFamily   int
		sendFile     bool
	}{
		{"IPv4", unix.AF_INET, unix.AF_INET, false},
		{"IPv4-sendfile", unix.AF_INET, unix.AF_INET, true},
		{"IPv6", unix.AF_INET6, unix.AF_INET6, false},
		{"IPv4-mapped", unix.AF_INET6, unix.AF_INET, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receiver := udpSocket(t, tc.recvFamily)
			sender := udpSocket(t, tc.senderFamily)
			require.NoError(t, unix.Bind(receiver, socketLoopback(tc.recvFamily)))
			dest := socketDestination(t, receiver, sender, tc.senderFamily != tc.recvFamily)

			before, err := reader.Read()
			require.NoError(t, err)
			payload := []byte{42}
			if tc.sendFile {
				require.NoError(t, unix.Connect(sender, dest))
				socketSendfile(t, sender, payload)
			} else {
				require.NoError(t, unix.Sendto(sender, payload, 0, dest))
			}
			var received [1]byte
			n, _, err := unix.Recvfrom(receiver, received[:], 0)
			require.NoError(t, err)
			require.Equal(t, len(payload), n)
			require.Equal(t, payload, received[:])
			after, err := reader.Read()
			require.NoError(t, err)
			require.Equal(t, before.UDPSent+1, after.UDPSent)
			require.Equal(t, before.UDPReceived+1, after.UDPReceived)
		})
	}
}

func socketDestination(t *testing.T, receiver, sender int, mapped bool) unix.Sockaddr {
	t.Helper()
	dest, err := unix.Getsockname(receiver)
	require.NoError(t, err)
	if mapped {
		require.NoError(t, unix.SetsockoptInt(sender, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0))
		dest = &unix.SockaddrInet6{
			Port: dest.(*unix.SockaddrInet4).Port,
			Addr: [16]byte{10: 0xff, 11: 0xff, 12: 127, 15: 1},
		}
	}
	return dest
}

func socketSendfile(t *testing.T, sender int, payload []byte) {
	t.Helper()
	file, err := os.CreateTemp(t.TempDir(), "socket-sendfile")
	require.NoError(t, err)
	defer file.Close()
	_, err = file.Write(payload)
	require.NoError(t, err)
	var offset int64
	n, err := unix.Sendfile(sender, int(file.Fd()), &offset, len(payload))
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
}

func udpSocket(t *testing.T, family int) int {
	t.Helper()
	fd := openWorkloadSocket(t, family, unix.IPPROTO_UDP)
	t.Cleanup(func() { _ = unix.Close(fd) })
	require.NoError(t, unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2}))
	return fd
}
