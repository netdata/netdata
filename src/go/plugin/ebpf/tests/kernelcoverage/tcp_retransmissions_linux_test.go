// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"net/netip"
	"os"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpretransmit"
)

// The reader observes the entire kernel. Run in a quiet disposable guest.
// All loss is confined to the receiving socket owned by the test.
func TestTCPRetransmissions(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_RETRANSMISSIONS") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}
	r, err := tcpretransmit.Open()
	require.NoError(t, err)
	defer r.Close()

	var want uint64
	for _, tc := range []struct {
		name   string
		family int
		peer   string
	}{
		{"ipv4", unix.AF_INET, "127.0.0.1"},
		{"ipv6", unix.AF_INET6, "::1"},
		{"mapped", unix.AF_INET6, "::ffff:127.0.0.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := netip.MustParseAddr(tc.peer)
			client, _ := openTCPSocket(t, tc.family)
			serverFamily := tc.family
			if host.Is4In6() {
				serverFamily = unix.AF_INET
			}
			for round := range 2 {
				listener, _ := openTCPSocket(t, serverFamily)
				require.NoError(t, unix.Bind(listener, socketLoopback(serverFamily)))
				require.NoError(t, unix.Listen(listener, 2))
				addr := socketDestination(t, listener, client, host.Is4In6())
				require.NoError(t, unix.Connect(client, addr))
				accepted, _, err := unix.Accept(listener)
				require.NoError(t, err)
				closeAccepted := ownTCPDescriptor(t, accepted)
				local, err := unix.Getsockname(accepted)
				require.NoError(t, err)
				var port int
				switch a := local.(type) {
				case *unix.SockaddrInet4:
					port = a.Port
				case *unix.SockaddrInet6:
					port = a.Port
				}

				// Reverse-direction retries must not belong to the active opener.
				exerciseRetry(t, accepted, client, false)
				sample, err := r.Recent(t.Context())
				require.NoError(t, err)
				require.Empty(t, sample.Groups)
				require.Zero(t, sample.Unattributed)

				// Keep a verified baseline through FIN_WAIT1 on the reconnect.
				retries := exerciseRetry(t, client, accepted, round == 1)
				want += retries
				sample, err = r.Recent(t.Context())
				require.NoError(t, err)
				require.Len(t, sample.Groups, 1)
				group := sample.Groups[0]
				require.Equal(t, retries, group.Count)
				require.Equal(t, host, group.Address)
				require.EqualValues(t, port, group.Port)
				require.NotZero(t, group.CgroupID)
				checkTCPWorkload(t, group.Workload)
				require.NotZero(t, group.NetNS)
				require.Zero(t, sample.Unattributed)

				if round == 0 {
					// The socket cookie survives this disconnect. Reuse the same
					// socket for a different port after total_retrans is reset.
					unspec := unix.RawSockaddr{Family: unix.AF_UNSPEC}
					_, _, errno := unix.Syscall(unix.SYS_CONNECT, uintptr(client), uintptr(unsafe.Pointer(&unspec)), unsafe.Sizeof(unspec))
					require.Zero(t, errno)
				}
				closeAccepted()
				idle, err := r.Recent(t.Context())
				require.NoError(t, err)
				require.Empty(t, idle.Groups)
				require.Zero(t, idle.Unattributed)
				counts, err := r.Snapshot()
				require.NoError(t, err)
				require.Equal(t, tcpretransmit.Counters{Grouped: want}, counts)
				t.Logf("peer %s port %d, TCP_INFO and observed segments %d", host, port, retries)
			}
		})
	}
}

func exerciseRetry(t *testing.T, sender, receiver int, halfClose bool) uint64 {
	t.Helper()
	info := func() *unix.TCPInfo {
		v, err := unix.GetsockoptTCPInfo(sender, unix.IPPROTO_TCP, unix.TCP_INFO)
		require.NoError(t, err)
		return v
	}
	start := info().Total_retrans
	dropSocketPackets(t, receiver)
	n, err := unix.Write(sender, []byte{42})
	require.NoError(t, err)
	require.Equal(t, 1, n)
	if halfClose {
		require.NoError(t, unix.Shutdown(sender, unix.SHUT_WR))
		const finWait1 = 4
		require.EqualValues(t, finWait1, info().State)
	}
	deadline := time.Now().Add(5 * time.Second)
	for info().Total_retrans == start {
		require.True(t, time.Now().Before(deadline), "sender never retried the dropped byte")
		time.Sleep(5 * time.Millisecond)
	}
	require.NoError(t, unix.SetsockoptInt(receiver, unix.SOL_SOCKET, unix.SO_DETACH_FILTER, 0))
	require.NoError(t, unix.SetsockoptTimeval(receiver, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 5}))
	var buf [1]byte
	// A signal can interrupt a blocking read with SO_RCVTIMEO.
	for {
		n, err = unix.Read(receiver, buf[:])
		if err != unix.EINTR || !time.Now().Before(deadline) {
			break
		}
	}
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, byte(42), buf[0])
	for info().Unacked != 0 {
		require.True(t, time.Now().Before(deadline), "no ACK after delivery")
		time.Sleep(5 * time.Millisecond)
	}
	return uint64(info().Total_retrans - start)
}

// Hold active opens in SYN_SENT across several ports so the ephemeral port
// range does not become the limiting factor. A rejected attempt may fail
// or establish. Neither result supplies a usable retransmission baseline.
func TestTCPRetransmissionCapacity(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_RETRANSMISSION_CAPACITY") != "1" {
		t.Skip("requires a quiet disposable VM with a high descriptor limit")
	}
	r, err := tcpretransmit.Open()
	require.NoError(t, err)
	defer r.Close()
	const capacity = 32768
	listen := func(drop bool) (int, unix.Sockaddr) {
		t.Helper()
		fd, _ := openTCPSocket(t, unix.AF_INET)
		require.NoError(t, unix.Bind(fd, socketLoopback(unix.AF_INET)))
		if drop {
			dropSocketPackets(t, fd)
		}
		require.NoError(t, unix.Listen(fd, 4))
		addr, err := unix.Getsockname(fd)
		require.NoError(t, err)
		return fd, addr
	}
	fds := make([]int, 0, capacity+1)
	defer func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()
	var dest unix.Sockaddr
	for i := range capacity + 1 {
		if i%4096 == 0 {
			_, dest = listen(true)
		}
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
		require.NoError(t, err)
		fds = append(fds, fd)
		require.ErrorIs(t, unix.Connect(fd, dest), unix.EINPROGRESS)
	}

	check := func(want tcpretransmit.Counters) {
		t.Helper()
		counts, err := r.Snapshot()
		require.NoError(t, err)
		require.Equal(t, want, counts)
	}
	check(tcpretransmit.Counters{Untracked: 1})
	listener, dest := listen(false)
	send := func() uint64 {
		t.Helper()
		client, closeClient := openTCPSocket(t, unix.AF_INET)
		defer closeClient()
		require.NoError(t, unix.Connect(client, dest))
		peer, _, err := unix.Accept(listener)
		require.NoError(t, err)
		defer unix.Close(peer)
		return exerciseRetry(t, client, peer, false)
	}
	require.Positive(t, send())
	check(tcpretransmit.Counters{Untracked: 2})
	batch, err := r.Recent(t.Context())
	require.NoError(t, err)
	require.Empty(t, batch.Groups)
	require.Zero(t, batch.Unattributed)
	require.NoError(t, unix.Close(fds[0]))
	fds = fds[1:]
	want := send()
	check(tcpretransmit.Counters{Grouped: want, Untracked: 2})
	batch, err = r.Recent(t.Context())
	require.NoError(t, err)
	require.Len(t, batch.Groups, 1)
	require.Equal(t, want, batch.Groups[0].Count)
	t.Logf("tracked %d, rejected two opens, recovered %d segments", capacity, want)
}
