// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"os"
	"testing"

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
	drop := unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K}
	filter := unix.SockFprog{Len: 1, Filter: &drop}
	require.NoError(t, unix.SetsockoptSockFprog(listener, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &filter))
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
