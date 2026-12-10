// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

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
