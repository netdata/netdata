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
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
)

// Tests close sockets at specific observation points. Also release them if a
// setup assertion aborts first, without closing a reused descriptor twice.
func ownTCPDescriptor(t *testing.T, fd int) func() {
	t.Helper()
	closeFD := sync.OnceFunc(func() { require.NoError(t, unix.Close(fd)) })
	t.Cleanup(closeFD)
	return closeFD
}

func checkTCPWorkload(t *testing.T, workload string) {
	t.Helper()
	if want, ok := os.LookupEnv("NETDATA_EBPF_TEST_TCP_WORKLOAD"); ok {
		require.Equal(t, want, workload)
	}
}

func openTCPSocket(t *testing.T, family int) (int, func()) {
	t.Helper()
	fd := openWorkloadSocket(t, family, unix.IPPROTO_TCP)
	return fd, ownTCPDescriptor(t, fd)
}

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
		client, closeClient := openTCPSocket(t, family)
		addr := socketDestination(t, listener, client, false)
		require.ErrorIs(t, unix.Connect(client, addr), unix.ECONNREFUSED)
		closeClient()
		want.Started++
		want.Refused++
		check()

		require.NoError(t, unix.Listen(listener, 2))
		clients := []int{family}
		if family == unix.AF_INET {
			clients = append(clients, unix.AF_INET6) // IPv4-mapped destination.
		}
		for _, clientFamily := range clients {
			client, closeClient := openTCPSocket(t, clientFamily)
			dest := socketDestination(t, listener, client, family != clientFamily)
			require.NoError(t, unix.Connect(client, dest))
			server, _, err := unix.Accept(listener)
			require.NoError(t, err)
			closeServer := ownTCPDescriptor(t, server)
			require.NoError(t, unix.SetsockoptLinger(server, unix.SOL_SOCKET, unix.SO_LINGER, &unix.Linger{Onoff: 1}))
			closeServer()
			closeClient()
			want.Started++
			want.Established++
			check()
		}
	}

	// A malformed family reaches the transport but emits no SYN.
	client, closeClient := openTCPSocket(t, unix.AF_INET)
	err = unix.Connect(client, &unix.SockaddrInet6{Addr: [16]byte{15: 1}, Port: 1})
	require.ErrorIs(t, err, unix.EAFNOSUPPORT)
	closeClient()
	want.Started++
	want.OtherError++
	want.OmittedDetails++ // The malformed destination has no trustworthy address.
	check()
	for range 2 {
		view, err := reader.Recent()
		require.NoError(t, err)
		require.EqualValues(t, 1, view.OmittedDetails)
		require.Len(t, view.Rows, 2)
		for _, row := range view.Rows {
			require.Equal(t, "refused", row.Outcome)
			checkTCPWorkload(t, row.Workload)
			require.EqualValues(t, 1, row.Count)
			require.True(t, row.Address.IsLoopback())
			require.Equal(t, row.First, row.Last)
		}
	}

	// Restoring TCP state synthesizes ESTABLISHED without making a connection.
	restored, closeRestored := openTCPSocket(t, unix.AF_INET)
	require.NoError(t, unix.SetsockoptInt(restored, unix.IPPROTO_TCP, unix.TCP_REPAIR, 1))
	require.NoError(t, unix.Connect(restored, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}, Port: 1}))
	closeRestored()
	check()

	reader.Close()
	_, err = reader.Snapshot()
	require.Error(t, err)
	_, err = reader.Recent()
	require.Error(t, err)
}

func TestTCPOutcomeCapacity(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM and a recommended file descriptor limit of 8192")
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
	const capacity = 4096
	fds := make([]int, 0, capacity+1)
	defer func() {
		for _, fd := range fds {
			unix.Close(fd)
		}
	}()
	pending := func() {
		t.Helper()
		fd := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
		fds = append(fds, fd)
		require.NoError(t, unix.SetNonblock(fd, true))
		require.ErrorIs(t, unix.Connect(fd, addr), unix.EINPROGRESS)
	}
	for range capacity {
		pending()
	}
	want := tcpoutcome.Counters{Started: capacity}
	check := func() {
		t.Helper()
		got, err := reader.Snapshot()
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	check()
	pending()
	want.Started++
	want.UnknownOutcomes++
	check()
	require.NoError(t, unix.Close(fds[capacity]))
	fds = fds[:capacity]
	view, err := reader.Recent()
	require.NoError(t, err)
	require.EqualValues(t, capacity, view.Pending)
	require.EqualValues(t, 1, view.UnknownOutcomes)
	require.Zero(t, view.OmittedDetails)
	require.Empty(t, view.Rows)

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
	pending()
	want.Started++
	check()
	for len(fds) > 0 {
		require.NoError(t, unix.Close(fds[0]))
		fds = fds[1:]
		want.ClosedPending++
	}
	check()
	view, err = reader.Recent()
	require.NoError(t, err)
	require.Zero(t, view.Pending)
	require.EqualValues(t, 1, view.UnknownOutcomes)
	require.Zero(t, view.OmittedDetails)
	for _, row := range view.Rows {
		if row.Outcome == "closed_pending" {
			require.Equal(t, want.ClosedPending, row.Count)
			return
		}
	}
	t.Fatal("missing closed_pending aggregate")
}

// A simultaneous open can enter SYN_RECV on a locally initiated socket.
// Closing it there can go directly to FIN_WAIT1 without an ESTABLISHED event.
func TestTCPOutcomeSimultaneousOpen(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}

	// Discard the first peer's reset, then withhold the final handshake at
	// the other peer. Both filters belong exclusively to the test sockets.
	open := func() (int, unix.Sockaddr, func()) {
		t.Helper()
		fd, closeFD := openTCPSocket(t, unix.AF_INET)
		require.NoError(t, unix.Bind(fd, socketLoopback(unix.AF_INET)))
		require.NoError(t, unix.SetNonblock(fd, true))
		dropSocketPackets(t, fd)
		address, err := unix.Getsockname(fd)
		require.NoError(t, err)
		return fd, address, closeFD
	}
	first, a, closeFirst := open()
	second, b, closeSecond := open()

	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()
	require.ErrorIs(t, unix.Connect(first, b), unix.EINPROGRESS)
	require.NoError(t, unix.SetsockoptInt(first, unix.SOL_SOCKET, unix.SO_DETACH_FILTER, 0))
	require.ErrorIs(t, unix.Connect(second, a), unix.EINPROGRESS)
	const synRecv = 3
	waitForTCPState(t, first, synRecv, time.Second)
	closeFirst()
	closeSecond()
	got, err := reader.Snapshot()
	require.NoError(t, err)
	require.Equal(t, tcpoutcome.Counters{Started: 2, ClosedPending: 2}, got)
}

func waitForTCPState(t *testing.T, fd int, state uint8, timeout time.Duration) *unix.TCPInfo {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
		require.NoError(t, err)
		if info.State == state {
			return info
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for TCP state %d, last state %d", state, info.State)
		}
		time.Sleep(time.Millisecond)
	}
}

func dropSocketPackets(t *testing.T, fd int) {
	t.Helper()
	drop := unix.SockFilter{Code: unix.BPF_RET | unix.BPF_K}
	filter := unix.SockFprog{Len: 1, Filter: &drop}
	require.NoError(t, unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &filter))
}

// Fast Open can defer the handshake until the first write. Without a write,
// the retry can still carry ECONNRESET from shutdown of the first attempt.
func TestTCPOutcomeFastOpenRetry(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM with client TCP Fast Open")
	}
	reserved, _ := openTCPSocket(t, unix.AF_INET)
	require.NoError(t, unix.Bind(reserved, socketLoopback(unix.AF_INET)))
	addr, err := unix.Getsockname(reserved)
	require.NoError(t, err)

	for _, tc := range []struct {
		name                         string
		retry, readBefore, readAfter bool
		want                         tcpoutcome.Counters
	}{
		{name: "fresh", want: tcpoutcome.Counters{Started: 1, ClosedPending: 1}},
		{name: "unread", retry: true, want: tcpoutcome.Counters{Started: 2, ClosedPending: 1, UnknownOutcomes: 1}},
		{name: "cleared before retry", retry: true, readBefore: true, want: tcpoutcome.Counters{Started: 2, ClosedPending: 2}},
		{name: "read during retry", retry: true, readAfter: true, want: tcpoutcome.Counters{Started: 2, ClosedPending: 1, UnknownOutcomes: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := tcpoutcome.Open()
			require.NoError(t, err)
			defer reader.Close()
			fd, closeFD := openTCPSocket(t, unix.AF_INET)
			require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_FASTOPEN_CONNECT, 1))
			require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_FASTOPEN_NO_COOKIE, 1))
			connect := func() {
				t.Helper()
				require.NoError(t, unix.Connect(fd, addr))
				info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
				require.NoError(t, err)
				const synSent = 2
				require.EqualValues(t, synSent, info.State, "Fast Open must defer the handshake")
			}
			readReset := func() {
				t.Helper()
				code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
				require.NoError(t, err)
				require.EqualValues(t, unix.ECONNRESET, code)
			}
			connect()
			if tc.retry {
				require.NoError(t, unix.Shutdown(fd, unix.SHUT_RDWR))
				if tc.readBefore {
					readReset()
				}
				connect()
				if tc.readAfter {
					readReset()
				}
			}
			closeFD()
			got, err := reader.Snapshot()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// The first write on a deferred retry can receive the same hard error again.
// Once a new SYN has gone out, that refusal belongs to the new attempt.
func TestTCPOutcomeFastOpenFreshRefusal(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM with client TCP Fast Open")
	}
	reserved, _ := openTCPSocket(t, unix.AF_INET)
	require.NoError(t, unix.Bind(reserved, socketLoopback(unix.AF_INET)))
	addr, err := unix.Getsockname(reserved)
	require.NoError(t, err)
	fd, closeFD := openTCPSocket(t, unix.AF_INET)
	require.NoError(t, unix.SetNonblock(fd, true))
	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()

	const tcpClose = 7
	require.ErrorIs(t, unix.Connect(fd, addr), unix.EINPROGRESS)
	waitForTCPState(t, fd, tcpClose, time.Second)
	// Reuse the socket without consuming the refusal via SO_ERROR.
	unspec := unix.RawSockaddr{Family: unix.AF_UNSPEC}
	_, _, errno := unix.Syscall(unix.SYS_CONNECT, uintptr(fd), uintptr(unsafe.Pointer(&unspec)), unsafe.Sizeof(unspec))
	require.Zero(t, errno)
	require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_FASTOPEN_CONNECT, 1))
	require.NoError(t, unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_FASTOPEN_NO_COOKIE, 1))
	require.NoError(t, unix.Connect(fd, addr))
	info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	require.NoError(t, err)
	require.Zero(t, info.Segs_out)
	n, err := unix.Write(fd, []byte("x"))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NotZero(t, waitForTCPState(t, fd, tcpClose, time.Second).Segs_out)
	code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
	require.NoError(t, err)
	require.EqualValues(t, unix.ECONNREFUSED, code)
	closeFD()
	got, err := reader.Snapshot()
	require.NoError(t, err)
	require.Equal(t, tcpoutcome.Counters{Started: 2, Refused: 2}, got)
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
		fd, closeFD := openTCPSocket(t, unix.AF_INET)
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
			waitForTCPState(t, fd, tcpClose, 10*time.Second)
		}
		code, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
		require.NoError(t, err)
		require.EqualValues(t, unix.EHOSTUNREACH, code, "fixture must preserve the previous error")
		closeFD()
		after, err := reader.Snapshot()
		require.NoError(t, err)
		want := before
		want.Started += 2
		want.ClosedPending++
		want.UnknownOutcomes++
		require.Equal(t, want, after, "silent peer sent no unreachable indication")
	}
}

func TestTCPOutcomeConcurrentRefusals(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}
	listener := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	defer unix.Close(listener)
	require.NoError(t, unix.Bind(listener, socketLoopback(unix.AF_INET)))
	addr, err := unix.Getsockname(listener)
	require.NoError(t, err)
	var ns unix.Stat_t
	require.NoError(t, unix.Stat("/proc/self/ns/net", &ns))
	reader, err := tcpoutcome.Open()
	require.NoError(t, err)
	defer reader.Close()

	const workers, attempts = 8, 128
	start := make(chan struct{})
	done := make(chan error, workers)
	for range workers {
		go func() {
			<-start
			for range attempts {
				fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM, unix.IPPROTO_TCP)
				if err != nil {
					done <- err
					return
				}
				err = unix.Connect(fd, addr)
				unix.Close(fd)
				if !errors.Is(err, unix.ECONNREFUSED) {
					done <- fmt.Errorf("expected connection refusal, got %v", err)
					return
				}
			}
			done <- nil
		}()
	}
	close(start)
	for range workers {
		require.NoError(t, <-done)
	}
	totals, err := reader.Snapshot()
	require.NoError(t, err)
	require.EqualValues(t, workers*attempts, totals.Refused)
	for range 2 {
		view, err := reader.Recent()
		require.NoError(t, err)
		require.Len(t, view.Rows, 1)
		row := view.Rows[0]
		require.Equal(t, totals.Refused, row.Count+view.OmittedDetails)
		require.Equal(t, totals.OmittedDetails, view.OmittedDetails)
		require.NotZero(t, row.CgroupID)
		require.EqualValues(t, ns.Ino, row.NetNS)
		require.EqualValues(t, addr.(*unix.SockaddrInet4).Port, row.Port)
		require.Equal(t, "refused", row.Outcome)
		require.False(t, row.First.Before(view.From))
		require.True(t, row.First.Before(row.Last))
		// All workers have drained before either scan starts.
		require.False(t, row.Last.After(view.ScanStart))
		require.True(t, view.ScanStart.Before(view.Through))
	}
}

func TestTCPOutcomeTimeNamespace(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_TCP_OUTCOMES") != "1" {
		t.Skip("requires a quiet privileged development VM")
	}
	if _, err := os.Stat("/proc/self/ns/time"); errors.Is(err, os.ErrNotExist) {
		t.Skip("kernel without time namespaces")
	}
	// The process clock is ahead by more than the entire retention period.
	// A reader using that offset as host time would evict all current keys.
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "unshare", "--time", "--boottime", "3700", "--fork",
		exe, "-test.v", "-test.run=^TestTCPOutcomeConcurrentRefusals$")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}
