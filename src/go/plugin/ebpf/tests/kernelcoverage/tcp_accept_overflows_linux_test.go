// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpaccept"
)

func listenOverflows(t *testing.T) uint64 {
	t.Helper()
	data, err := os.ReadFile("/proc/net/netstat")
	require.NoError(t, err)
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if !strings.HasPrefix(line, "TcpExt:") {
			continue
		}
		for j, key := range strings.Fields(line) {
			if key == "ListenOverflows" {
				value, err := strconv.ParseUint(strings.Fields(lines[i+1])[j], 10, 64)
				require.NoError(t, err)
				return value
			}
		}
	}
	t.Fatal("missing TcpExt.ListenOverflows")
	return 0
}

// Run only in a quiet guest. The listener predates attachment, and the
// first userspace SO_COOKIE read is deliberately after the overflow.
func TestTCPAcceptOverflows(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_ACCEPT_OVERFLOWS") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}
	for _, tc := range []struct {
		name, address string
		family        int
	}{
		{"ipv4", "127.0.0.1", unix.AF_INET},
		{"ipv6", "::1", unix.AF_INET6},
		{"mapped", "::ffff:127.0.0.1", unix.AF_INET6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, closeListener := openTCPSocket(t, tc.family)
			addr := netip.MustParseAddr(tc.address)
			bind := socketLoopback(tc.family)
			if addr.Is4In6() {
				require.NoError(t, unix.SetsockoptInt(listener, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 0))
				bind = &unix.SockaddrInet6{Addr: addr.As16()}
			}
			require.NoError(t, unix.Bind(listener, bind))
			require.NoError(t, unix.Listen(listener, 2))
			dst, err := unix.Getsockname(listener)
			require.NoError(t, err)
			var port int
			switch a := dst.(type) {
			case *unix.SockaddrInet4:
				port = a.Port
			case *unix.SockaddrInet6:
				port = a.Port
			}
			reader, err := tcpaccept.Open()
			require.NoError(t, err)
			defer reader.Close()
			before := listenOverflows(t)
			for range 20 {
				client, closeClient := openTCPSocket(t, tc.family)
				require.NoError(t, unix.SetNonblock(client, true))
				err := unix.Connect(client, dst)
				if err != nil {
					require.ErrorIs(t, err, unix.EINPROGRESS)
				}
				closeClient()
			}
			cookie, err := unix.GetsockoptUint64(listener, unix.SOL_SOCKET, unix.SO_COOKIE)
			require.NoError(t, err)
			ns, err := unix.GetsockoptUint64(listener, unix.SOL_SOCKET, unix.SO_NETNS_COOKIE)
			require.NoError(t, err)
			closeListener()
			time.Sleep(30 * time.Millisecond)
			after := listenOverflows(t)
			require.Greater(t, after, before)
			sample, err := reader.Recent(t.Context())
			require.NoError(t, err)
			require.Equal(t, after, listenOverflows(t))
			require.Zero(t, sample.Unattributed)
			require.Len(t, sample.Groups, 1)
			g := sample.Groups[0]
			require.Equal(t, tcpaccept.Key{NetNS: ns, Listener: cookie}, g.Key)
			checkTCPWorkload(t, g.Workload)
			require.Equal(t, addr, g.Address)
			require.Equal(t, uint16(port), g.Port)
			require.Equal(t, after-before, g.Count)
			counts, err := reader.Snapshot()
			require.NoError(t, err)
			require.Equal(t, tcpaccept.Counters{Grouped: g.Count}, counts)
			idle, err := reader.Recent(t.Context())
			require.NoError(t, err)
			require.Empty(t, idle.Groups)
			require.Zero(t, idle.Unattributed)
		})
	}
}
