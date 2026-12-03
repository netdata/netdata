// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

const (
	socketPIDWorker        = "NETDATA_EBPF_TEST_SOCKET_PID_WORKER"
	socketPIDWorkerFirstFD = 3 // First inherited descriptor from exec.Cmd.ExtraFiles.
)

var socketPIDCases = []struct {
	name       string
	recvFamily int
	sendFamily int
	protocol   int
	sendfile   bool
}{
	{"TCP-IPv4", unix.AF_INET, unix.AF_INET, unix.IPPROTO_TCP, false},
	{"TCP-IPv6", unix.AF_INET6, unix.AF_INET6, unix.IPPROTO_TCP, false},
	{"TCP-splice", unix.AF_INET, unix.AF_INET, unix.IPPROTO_TCP, true},
	{"UDP-IPv4", unix.AF_INET, unix.AF_INET, unix.IPPROTO_UDP, false},
	{"UDP-IPv6", unix.AF_INET6, unix.AF_INET6, unix.IPPROTO_UDP, false},
	{"UDP-IPv4-mapped", unix.AF_INET, unix.AF_INET6, unix.IPPROTO_UDP, false},
	{"UDP-sendfile", unix.AF_INET, unix.AF_INET, unix.IPPROTO_UDP, true},
}

func init() {
	if os.Getenv(socketPIDWorker) != "" {
		// Package initialization runs on the process leader. Keep it reserved
		// for main so the test goroutine issues I/O from a different thread.
		runtime.LockOSThread()
	}
}

func TestSocketPIDs(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_PIDS") != "1" {
		t.Skip("requires a privileged development VM with IPv4 and IPv6 loopback")
	}
	r, err := socket.Open(true)
	require.NoError(t, err)
	defer r.Close()
	pids, ok := r.(socket.PIDMapReader)
	require.True(t, ok, "PID-enabled reader must expose the process map")

	for _, tc := range socketPIDCases {
		fd := openWorkloadSocket(t, tc.recvFamily, tc.protocol)
		// Keep the parent's listener until after probes are detached.
		// The parent sets it up without doing accounted I/O.
		receiver := os.NewFile(uintptr(fd), "socket-pid-listener")
		t.Cleanup(func() { _ = receiver.Close() })
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, unix.Bind(fd, socketLoopback(tc.recvFamily)))
			if tc.protocol == unix.IPPROTO_TCP {
				require.NoError(t, unix.Listen(fd, 1))
			}

			before, err := r.Read()
			require.NoError(t, err)
			// The listener can queue the whole payload before the receiver
			// starts, keeping the sizes of the split stream reads predictable.
			senderPID := runSocketPIDWorker(t, tc.name+"/send", receiver)
			receiverPID := runSocketPIDWorker(t, tc.name+"/receive", receiver)
			require.NotEqual(t, senderPID, receiverPID)
			after, err := r.Read()
			require.NoError(t, err)

			sender, err := pids.ReadPID(senderPID)
			require.NoError(t, err)
			recvd, err := pids.ReadPID(receiverPID)
			require.NoError(t, err)
			t.Logf("sender TGID %d: %+v", senderPID, sender)
			t.Logf("receiver TGID %d: %+v", receiverPID, recvd)

			if tc.protocol == unix.IPPROTO_TCP {
				wantSender := socket.PIDSnapshot{BytesSent: tcpPayloadSize(tc.sendfile), TCPSent: 2, TCPClose: 1}
				if tc.sendFamily == unix.AF_INET {
					wantSender.TCPConnectIPv4 = 1
				} else {
					wantSender.TCPConnectIPv6 = 1
				}
				if tc.sendfile {
					// The rejected send enters tcp_sendmsg. Sendfile and splice
					// reach it on newer kernels and use tcp_sendpage on older ones.
					require.GreaterOrEqual(t, sender.TCPSent, uint64(1))
					require.LessOrEqual(t, sender.TCPSent, uint64(3))
					wantSender.TCPSent = sender.TCPSent
				}
				require.Equal(t, wantSender, sender)
				minCleanupCalls := uint64(2)
				if tc.sendfile {
					minCleanupCalls = 1
				}
				require.GreaterOrEqual(t, recvd.TCPReceived, minCleanupCalls)
				require.Equal(t, socket.PIDSnapshot{
					BytesReceived: tcpPayloadSize(tc.sendfile),
					TCPReceived:   recvd.TCPReceived,
					TCPClose:      1,
				}, recvd)
				require.GreaterOrEqual(t, after.TCPSent, before.TCPSent+sender.TCPSent)
				require.GreaterOrEqual(t, after.TCPReceived, before.TCPReceived+recvd.TCPReceived)
				require.GreaterOrEqual(t, after.TCPClose, before.TCPClose+2)
				require.GreaterOrEqual(t, after.TCPConnectIPv4, before.TCPConnectIPv4+sender.TCPConnectIPv4)
				require.GreaterOrEqual(t, after.TCPConnectIPv6, before.TCPConnectIPv6+sender.TCPConnectIPv6)
			} else {
				require.Equal(t, socket.PIDSnapshot{UDPSent: 1}, sender)
				require.Equal(t, socket.PIDSnapshot{UDPReceived: 1}, recvd)
				require.GreaterOrEqual(t, after.UDPSent, before.UDPSent+1)
				require.GreaterOrEqual(t, after.UDPReceived, before.UDPReceived+1)
			}

			_, err = pids.ReadPID(uint32(os.Getpid()))
			require.ErrorIs(t, err, unix.ENOENT, "socket operations must not be attributed to the parent")
			rows, err := pids.ReadPIDs(t.Context())
			require.NoError(t, err)
			all := make(map[uint32]socket.PIDSnapshot, len(rows))
			for _, row := range rows {
				all[row.PID] = row.Counters
			}
			require.Equal(t, sender, all[senderPID])
			require.Equal(t, recvd, all[receiverPID])
			for _, pid := range []uint32{senderPID, receiverPID} {
				require.NoError(t, pids.DeletePID(pid))
				_, err := pids.ReadPID(pid)
				require.ErrorIs(t, err, unix.ENOENT)
			}
		})
	}
}

func runSocketPIDWorker(t *testing.T, mode string, files ...*os.File) uint32 {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := socketPIDWorkerCommand(t, ctx, mode, files...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return uint32(cmd.Process.Pid)
}

func socketPIDWorkerCommand(t *testing.T, ctx context.Context, mode string, files ...*os.File) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestSocketPIDWorker$")
	cmd.Env = append(os.Environ(), socketPIDWorker+"="+mode)
	cmd.ExtraFiles = files
	return cmd
}

func TestSocketPIDWorker(t *testing.T) {
	mode := os.Getenv(socketPIDWorker)
	if mode == "" {
		t.Skip("started by TestSocketPIDs")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	require.NotEqual(t, os.Getpid(), unix.Gettid(), "the worker must issue I/O on a non-leader thread")

	name, role, _ := strings.Cut(mode, "/")
	const receiver = socketPIDWorkerFirstFD
	switch name {
	case "concurrent-receive":
		receiveConcurrentSockets(t, receiver, role == "splice")
		return
	case "receive-results":
		receiveSocketResults(t, receiver, role)
		return
	case "TLS", "TLS-splice":
		runSocketTLSWorker(t, receiver, role, name == "TLS-splice")
		return
	case "retransmit":
		runSocketRetransmitWorkload(t)
		return
	case "retransmit-holder":
		waitForSocketRetransmit(t, receiver)
		return
	case "zerocopy":
		receiveTCPZeroCopy(t, receiver, role)
		return
	}
	for _, tc := range socketPIDCases {
		if tc.name != name {
			continue
		}
		switch role {
		case "send":
			fd := openWorkloadSocket(t, tc.sendFamily, tc.protocol)
			defer unix.Close(fd)
			dest := socketDestination(t, receiver, fd, tc.sendFamily != tc.recvFamily)
			if tc.protocol == unix.IPPROTO_TCP {
				sendWorkloadTCP(t, fd, dest, tc.sendfile)
			} else {
				payload := []byte{42}
				if tc.sendfile {
					require.NoError(t, unix.Connect(fd, dest))
					socketSendfile(t, fd, payload)
				} else {
					require.NoError(t, unix.Sendto(fd, payload, 0, dest))
				}
			}
		case "receive":
			if tc.protocol == unix.IPPROTO_TCP {
				receiveWorkloadTCP(t, receiver, tc.sendfile)
			} else {
				var payload [1]byte
				n, _, err := unix.Recvfrom(receiver, payload[:], 0)
				require.NoError(t, err)
				require.Equal(t, 1, n)
				require.Equal(t, [1]byte{42}, payload)
			}
		default:
			t.Fatalf("unknown socket worker role %q", role)
		}
		return
	}
	t.Fatalf("unknown socket workload %q", name)
}

func openWorkloadSocket(t *testing.T, family, protocol int) int {
	t.Helper()
	kind := unix.SOCK_DGRAM
	if protocol == unix.IPPROTO_TCP {
		kind = unix.SOCK_STREAM
	}
	fd, err := unix.Socket(family, kind|unix.SOCK_CLOEXEC, protocol)
	require.NoError(t, err)
	return fd
}

func socketLoopback(family int) unix.Sockaddr {
	if family == unix.AF_INET6 {
		return &unix.SockaddrInet6{Addr: [16]byte{15: 1}}
	}
	return &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}
}

const (
	tcpPayload      = 512
	tcpSendfileSize = 128
	tcpSpliceSize   = 64
)

func tcpPayloadSize(splice bool) uint64 {
	if splice {
		return tcpSendfileSize + tcpSpliceSize
	}
	return tcpPayload
}

func sendWorkloadTCP(t *testing.T, fd int, dest unix.Sockaddr, splice bool) {
	t.Helper()
	require.NoError(t, unix.Connect(fd, dest))
	transferWorkloadTCP(t, fd, splice)
	require.NoError(t, unix.Shutdown(fd, unix.SHUT_WR))
	_, err := unix.SendmsgN(fd, make([]byte, 17), nil, nil, unix.MSG_NOSIGNAL)
	require.ErrorIs(t, err, unix.EPIPE)
}

func transferWorkloadTCP(t *testing.T, fd int, splice bool) {
	t.Helper()
	if splice {
		socketSendfile(t, fd, bytes.Repeat([]byte{42}, tcpSendfileSize))
		pipe := workloadPipe(t)
		n, err := unix.Write(pipe[1], bytes.Repeat([]byte{43}, tcpSpliceSize))
		require.NoError(t, err)
		require.Equal(t, tcpSpliceSize, n)
		moved, err := unix.Splice(pipe[0], nil, fd, nil, tcpSpliceSize, 0)
		require.NoError(t, err)
		require.EqualValues(t, tcpSpliceSize, moved)
	} else {
		n, err := unix.SendmsgN(fd, bytes.Repeat([]byte{42}, tcpPayload), nil, nil, unix.MSG_NOSIGNAL)
		require.NoError(t, err)
		require.Equal(t, tcpPayload, n)
	}
}

func receiveWorkloadTCP(t *testing.T, listener int, splice bool) {
	t.Helper()
	fd, _, err := unix.Accept4(listener, unix.SOCK_CLOEXEC)
	require.NoError(t, err)
	defer unix.Close(fd)
	readWorkloadTCP(t, fd, splice)
	if !splice {
		_, _, err = unix.Recvfrom(fd, make([]byte, tcpPayload), unix.MSG_OOB|unix.MSG_DONTWAIT)
		require.ErrorIs(t, err, unix.EINVAL, "the sender sent no urgent data")
	}
}

func readWorkloadTCP(t *testing.T, fd int, splice bool) {
	t.Helper()
	if splice {
		pipe := workloadPipe(t)
		left := int(tcpPayloadSize(true))
		for left > 0 {
			moved, err := unix.Splice(fd, nil, pipe[1], nil, left, 0)
			require.NoError(t, err)
			require.Positive(t, moved)
			left -= int(moved)
		}
		payload := make([]byte, int(tcpPayloadSize(true)))
		n, err := unix.Read(pipe[0], payload)
		require.NoError(t, err)
		require.Equal(t, len(payload), n)
		require.Equal(t, bytes.Repeat([]byte{42}, tcpSendfileSize), payload[:tcpSendfileSize])
		require.Equal(t, bytes.Repeat([]byte{43}, tcpSpliceSize), payload[tcpSendfileSize:])
		return
	}

	// The second read requests more bytes than remain in the stream.
	buf := make([]byte, tcpPayload)
	n, err := unix.Read(fd, buf[:128])
	require.NoError(t, err)
	require.Equal(t, 128, n)
	require.Equal(t, bytes.Repeat([]byte{42}, n), buf[:n])
	n, err = unix.Read(fd, buf)
	require.NoError(t, err)
	require.Equal(t, tcpPayload-128, n)
	require.Equal(t, bytes.Repeat([]byte{42}, n), buf[:n])
}

func workloadPipe(t *testing.T) [2]int {
	t.Helper()
	var pipe [2]int
	require.NoError(t, unix.Pipe2(pipe[:], unix.O_CLOEXEC))
	t.Cleanup(func() {
		_ = unix.Close(pipe[0])
		_ = unix.Close(pipe[1])
	})
	return pipe
}
