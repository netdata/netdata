// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
)

// This observer is deliberately node-wide. Run on a quiet guest with no
// unrelated outbound connects, including connections from the test driver.
func TestTCPOutcomes(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}
	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()

	var want tcpoutcome.Counters
	check := func() {
		t.Helper()
		got, err := reader.Snapshot()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check()
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		listener := openWorkloadSocket(t, family, unix.IPPROTO_TCP)
		defer unix.Close(listener)
		require.NoError(t, unix.Bind(listener, socketLoopback(family)))
		// A bound but non-listening port is reserved for the refusal.
		client := openWorkloadSocket(t, family, unix.IPPROTO_TCP)
		addr := socketDestination(t, listener, client, false)
		require.ErrorIs(t, unix.Connect(client, addr), unix.ECONNREFUSED)
		require.NoError(t, unix.Close(client))
		want.Started++
		want.Refused++
		check()

		require.NoError(t, unix.Listen(listener, 2))
		clients := []int{family}
		if family == unix.AF_INET {
			clients = append(clients, unix.AF_INET6) // IPv4-mapped destination.
		}
		for _, clientFamily := range clients {
			client = openWorkloadSocket(t, clientFamily, unix.IPPROTO_TCP)
			dest := socketDestination(t, listener, client, family != clientFamily)
			require.NoError(t, unix.Connect(client, dest))
			server, _, err := unix.Accept(listener)
			require.NoError(t, err)
			require.NoError(t, unix.SetsockoptLinger(server, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1}))
			require.NoError(t, unix.Close(server))
			require.NoError(t, unix.Close(client))
			want.Started++
			want.Established++
			check()
		}
	}

	// A malformed family reaches the transport but emits no SYN.
	client := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	err = unix.Connect(client, &unix.SockaddrInet6{Addr: [16]byte{15: 1}, Port: 1})
	require.ErrorIs(t, err, unix.EAFNOSUPPORT)
	require.NoError(t, unix.Close(client))
	want.Started++
	want.OtherError++
	check()

	// Restoring TCP state synthesizes ESTABLISHED without making a connection.
	restored := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	require.NoError(t, unix.SetsockoptInt(restored, unix.IPPROTO_TCP, unix.TCP_REPAIR, 1))
	require.NoError(t, unix.Connect(restored, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 1}))
	require.NoError(t, unix.Close(restored))
	check()

	reader.Close()
	_, err = reader.Snapshot()
	require.Error(t, err)
}

func TestTCPOutcomeCapacity(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM and at least 4100 free descriptors")
	}

	listener := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	defer unix.Close(listener)
	require.NoError(t, unix.Bind(listener, socketLoopback(unix.AF_INET)))
	// Drop SYNs only at this fixture's listener. No namespace or firewall changes.
	dropSocketPackets(t, listener)
	require.NoError(t, unix.Listen(listener, 1))
	addr, err := unix.Getsockname(listener)
	require.NoError(t, err)

	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()
	pending := func() int {
		t.Helper()
		fd := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
		require.NoError(t, unix.SetNonblock(fd, true))
		require.ErrorIs(t, unix.Connect(fd, addr), unix.EINPROGRESS)
		return fd
	}

	const capacity = 4096
	var fds []int
	defer func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()
	for range capacity {
		fds = append(fds, pending())
	}
	want := tcpoutcome.Counters{Started: capacity}
	check := func() {
		t.Helper()
		got, err := reader.Snapshot()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check()
	overflow := pending()
	want.Started++
	want.UnknownOutcomes++
	check()
	require.NoError(t, unix.Close(overflow))

	// Cancel and reconnect on the same socket while all other slots stay occupied.
	// shutdown() on SYN_SENT disconnects without releasing the descriptor.
	require.NoError(t, unix.Shutdown(fds[0], unix.SHUT_RDWR))
	want.ClosedPending++
	check()
	// The canceled attempt can leave ECONNRESET in sk_err. Force the retry
	// to fail before assigning a source port, without first reading SO_ERROR.
	port := addr.(*unix.SockaddrInet4).Port
	err = unix.SetsockoptInt(fds[0], unix.IPPROTO_IP, unix.IP_LOCAL_PORT_RANGE, port<<16|port)
	if !errors.Is(err, unix.ENOPROTOOPT) {
		require.NoError(t, err)
		require.ErrorIs(t, unix.Connect(fds[0], addr), unix.EADDRNOTAVAIL)
		want.Started++
		want.LocalError++
		check()
		require.NoError(t, unix.SetsockoptInt(fds[0], unix.IPPROTO_IP, unix.IP_LOCAL_PORT_RANGE, 0))
	}
	require.ErrorIs(t, unix.Connect(fds[0], addr), unix.EINPROGRESS)
	want.Started++
	check()
	require.NoError(t, unix.Close(fds[0]))
	fds = fds[1:]
	want.ClosedPending++
	check()
	fds = append(fds, pending())
	want.Started++
	check()
	for len(fds) > 0 {
		require.NoError(t, unix.Close(fds[0]))
		fds = fds[1:]
		want.ClosedPending++
	}
	check()
}

// A simultaneous open can enter SYN_RECV on a locally initiated socket.
// Closing it there can go directly to FIN_WAIT1 without an ESTABLISHED event.
func TestTCPOutcomeSimultaneousOpen(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}

	// Discard the first peer's reset, then withhold the final handshake at
	// the other peer. Both filters belong exclusively to the test sockets.
	open := func() (int, unix.Sockaddr) {
		t.Helper()
		fd := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
		require.NoError(t, unix.Bind(fd, socketLoopback(unix.AF_INET)))
		require.NoError(t, unix.SetNonblock(fd, true))
		dropSocketPackets(t, fd)
		address, err := unix.Getsockname(fd)
		require.NoError(t, err)
		return fd, address
	}
	first, a := open()
	second, b := open()

	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()
	require.ErrorIs(t, unix.Connect(first, b), unix.EINPROGRESS)
	require.NoError(t, unix.SetsockoptInt(first, unix.SOL_SOCKET, unix.SO_DETACH_FILTER, 0))
	require.ErrorIs(t, unix.Connect(second, a), unix.EINPROGRESS)
	info, err := unix.GetsockoptTCPInfo(first, unix.IPPROTO_TCP, unix.TCP_INFO)
	require.NoError(t, err)
	const synRecv = 3
	require.EqualValues(t, synRecv, info.State)
	require.NoError(t, unix.Close(first))
	require.NoError(t, unix.Close(second))
	got, err := reader.Snapshot()
	require.NoError(t, err)
	require.Equal(t, tcpoutcome.Counters{Started: 2, ClosedPending: 2}, got)
}

func dropSocketPackets(t *testing.T, fd int) {
	t.Helper()
	drop := unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K}
	filter := unix.SockFprog{Len: 1, Filter: &drop}
	require.NoError(t, unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &filter))
}

func TestTCPOutcomeInheritedError(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM with ip and nft")
	}
	// Keep both the unreachable peer and the silent retry in a disposable
	// network namespace. No rules are installed on the host.
	const child = "NETDATA_EBPF_TCP_RETRY_CHILD"
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "-test.v", "-test.run=^TestTCPOutcomeInheritedError$")
		cmd.Env = append(os.Environ(), child+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET}
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}

	parent, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", os.Getppid()))
	require.NoError(t, err)
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.NotEqual(t, parent, current)
	out, err := exec.CommandContext(t.Context(), "ip", "link", "set", "lo", "up").CombinedOutput()
	require.NoError(t, err, "%s", out)
	rules := exec.CommandContext(t.Context(), "nft", "-f", "-")
	rules.Stdin = strings.NewReader(`add table inet retry
add chain inet retry input { type filter hook input priority 0; policy accept; }
add rule inet retry input iifname "lo" tcp dport 29733 reject with icmpx type host-unreachable
add rule inet retry input iifname "lo" tcp dport 29731 drop
`)
	out, err = rules.CombinedOutput()
	require.NoError(t, err, "%s", out)

	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()
	for _, expire := range []bool{false, true} {
		before, err := reader.Snapshot()
		require.NoError(t, err)
		fd := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
		require.NoError(t, unix.SetNonblock(fd, true))
		require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_SYNCNT, 1))
		addr := socketLoopback(unix.AF_INET).(*unix.SockaddrInet4)
		addr.Port = 29733
		require.ErrorIs(t, unix.Connect(fd, addr), unix.EINPROGRESS)
		require.NoError(t, unix.Shutdown(fd, unix.SHUT_RDWR))
		addr.Port = 29731
		require.ErrorIs(t, unix.Connect(fd, addr), unix.EINPROGRESS)
		if expire {
			// Polling for writability may wake on the inherited soft error.
			// Wait for TCP_CLOSE without consuming the error instead.
			const tcpClose = 7
			require.Eventually(t, func() bool {
				info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
				return err == nil && info.State == tcpClose
			}, 10*time.Second, 25*time.Millisecond)
		}
		code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		require.NoError(t, err)
		require.EqualValues(t, unix.EHOSTUNREACH, code, "fixture must preserve the previous error")
		require.NoError(t, unix.Close(fd))
		after, err := reader.Snapshot()
		require.NoError(t, err)
		require.Equal(t, before.Unreachable, after.Unreachable, "silent peer sent no unreachable indication")
		require.Equal(t, before.UnknownOutcomes+1, after.UnknownOutcomes)
		require.Equal(t, before.ClosedPending+1, after.ClosedPending)
	}
}
