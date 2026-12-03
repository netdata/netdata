// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

const (
	concurrentSocketReads = 32
	concurrentPayloadLen  = 128
)

func TestSocketConcurrentReceive(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_COMPLETION") != "1" {
		t.Skip("requires a privileged development VM with socket completion hooks and procfs")
	}
	for _, operation := range []struct {
		name    string
		syscall uint64
	}{
		{"read", unix.SYS_READ},
		{"splice", unix.SYS_SPLICE},
	} {
		t.Run(operation.name, func(t *testing.T) {
			reader, err := socket.Open(true)
			require.NoError(t, err)
			t.Cleanup(reader.Close)
			pids, ok := reader.(socket.PIDMapReader)
			require.True(t, ok)

			listener := openSocketListener(t)
			var senders [concurrentSocketReads]int
			var receivers [concurrentSocketReads]*os.File
			for i := range senders {
				senders[i], receivers[i] = connectSocketPair(t, listener)
				require.NoError(t, unix.SetsockoptInt(int(receivers[i].Fd()), unix.SOL_SOCKET, unix.SO_RCVLOWAT, concurrentPayloadLen))
			}

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := socketPIDWorkerCommand(t, ctx, "concurrent-receive/"+operation.name, receivers[:]...)
			// Avoid interrupting individual blocking reads with Go's preemption signal.
			cmd.Env = append(cmd.Env, "GODEBUG="+os.Getenv("GODEBUG")+",asyncpreemptoff=1")
			var output bytes.Buffer
			cmd.Stdout, cmd.Stderr = &output, &output
			require.NoError(t, cmd.Start())
			var waited bool
			defer func() {
				if !waited {
					cancel()
					_ = cmd.Wait()
					t.Log(output.String())
				}
			}()
			for _, fd := range receivers {
				require.NoError(t, fd.Close())
			}

			pid := cmd.Process.Pid
			var blocked int
			require.Eventually(t, func() bool {
				blocked = countBlockedSocketThreads(pid, operation.syscall)
				return blocked == concurrentSocketReads
			}, 15*time.Second, 20*time.Millisecond, "waiting for %d worker threads to block on distinct TCP streams", concurrentSocketReads)
			t.Logf("observed %d blocked %s calls in TGID %d", blocked, operation.name, pid)
			for i, sender := range senders {
				writeSocketPayload(t, sender, concurrentSocketPayload(i))
			}
			err = cmd.Wait()
			waited = true
			require.NoError(t, err, "%s", output.String())

			row, err := pids.ReadPID(uint32(pid))
			require.NoError(t, err)
			require.EqualValues(t, concurrentSocketReads*concurrentPayloadLen, row.BytesReceived)
			require.Positive(t, row.TCPReceived)
		})
	}
}

func openSocketListener(t *testing.T) int {
	t.Helper()
	listener := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	t.Cleanup(func() { _ = unix.Close(listener) })
	require.NoError(t, unix.Bind(listener, socketLoopback(unix.AF_INET)))
	require.NoError(t, unix.Listen(listener, 1))
	return listener
}

func connectSocketPair(t *testing.T, listener int) (int, *os.File) {
	t.Helper()
	sender := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	t.Cleanup(func() { _ = unix.Close(sender) })
	destination, err := unix.Getsockname(listener)
	require.NoError(t, err)
	require.NoError(t, unix.Connect(sender, destination))
	receiver, _, err := unix.Accept4(listener, unix.SOCK_CLOEXEC)
	require.NoError(t, err)
	file := os.NewFile(uintptr(receiver), "socket-receiver")
	t.Cleanup(func() { _ = file.Close() })
	return sender, file
}

func writeSocketPayload(t *testing.T, fd int, payload []byte) {
	t.Helper()
	n, err := unix.SendmsgN(fd, payload, nil, nil, unix.MSG_NOSIGNAL)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
}

func countBlockedSocketThreads(pid int, syscall uint64) int {
	taskDir := filepath.Join("/proc", strconv.Itoa(pid), "task")
	threads, err := os.ReadDir(taskDir)
	if err != nil {
		return 0
	}
	var blocked [concurrentSocketReads]bool
	for _, thread := range threads {
		path := filepath.Join(taskDir, thread.Name())
		status, err := os.ReadFile(filepath.Join(path, "status"))
		if err != nil || !bytes.Contains(status, []byte("\nState:\tS")) {
			continue
		}
		call, err := os.ReadFile(filepath.Join(path, "syscall"))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(call))
		if len(fields) < 2 || fields[0] != strconv.FormatUint(syscall, 10) {
			continue
		}
		fd, err := strconv.ParseUint(fields[1], 0, 64)
		if err == nil && fd >= socketPIDWorkerFirstFD && fd < socketPIDWorkerFirstFD+uint64(len(blocked)) {
			blocked[fd-socketPIDWorkerFirstFD] = true
		}
	}
	count := 0
	for _, waiting := range blocked {
		if waiting {
			count++
		}
	}
	return count
}

func receiveConcurrentSockets(t *testing.T, firstFD int, splice bool) {
	t.Helper()
	results := make(chan error, concurrentSocketReads)
	for i := range concurrentSocketReads {
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()
			results <- receiveConcurrentSocket(firstFD+i, concurrentSocketPayload(i), splice)
		}()
	}
	for range concurrentSocketReads {
		require.NoError(t, <-results)
	}
}

func receiveConcurrentSocket(fd int, want []byte, splice bool) error {
	defer unix.Close(fd)
	if splice {
		var pipe [2]int
		if err := unix.Pipe2(pipe[:], unix.O_CLOEXEC); err != nil {
			return fmt.Errorf("create splice pipe for fd %d: %w", fd, err)
		}
		defer unix.Close(pipe[0])
		defer unix.Close(pipe[1])
		for moved := 0; moved < len(want); {
			n, err := unix.Splice(fd, nil, pipe[1], nil, len(want)-moved, 0)
			if err != nil {
				return fmt.Errorf("splice fd %d after %d bytes: %w", fd, moved, err)
			}
			if n == 0 {
				return fmt.Errorf("splice fd %d ended after %d of %d bytes", fd, moved, len(want))
			}
			moved += int(n)
		}
		fd = pipe[0]
	}
	got := make([]byte, len(want))
	n, err := unix.Read(fd, got)
	if err != nil || n != len(want) || !bytes.Equal(got, want) {
		return fmt.Errorf("read fd %d delivered %d of %d expected bytes: %v", fd, n, len(want), err)
	}
	return nil
}

func concurrentSocketPayload(index int) []byte {
	return bytes.Repeat([]byte{byte(index + 1)}, concurrentPayloadLen)
}

const (
	batchSocketPayload = "first part, short final part"
	batchFirstLen      = 12
	peekSocketPayload  = "peek then read"
	peekReadLen        = 7
	rawSocketPayload   = "TCP payload on a raw socket"
	timestampPayload   = "timestamp this TCP packet"
)

func TestSocketReceiveResults(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_COMPLETION") != "1" {
		t.Skip("requires a privileged development VM with socket completion hooks")
	}
	reader, err := socket.Open(true)
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	pids, ok := reader.(socket.PIDMapReader)
	require.True(t, ok)
	listener := openSocketListener(t)
	for _, tc := range []struct {
		name     string
		input    string
		wantRead uint64
		wantSend uint64
	}{
		{"batch", batchSocketPayload, uint64(len(batchSocketPayload)), 0},
		{"peek", peekSocketPayload, uint64(len(peekSocketPayload) + peekReadLen), 0},
		{"error-queue", "", 0, uint64(len(timestampPayload))},
		{"raw", "", 0, uint64(len(rawSocketPayload))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sender, receiver := connectSocketPair(t, listener)
			if tc.input != "" {
				writeSocketPayload(t, sender, []byte(tc.input))
				require.NoError(t, unix.Shutdown(sender, unix.SHUT_WR))
			}
			pid := runSocketPIDWorker(t, "receive-results/"+tc.name, receiver)
			row, err := pids.ReadPID(pid)
			require.NoError(t, err)
			require.Equal(t, tc.wantRead, row.BytesReceived)
			require.Equal(t, tc.wantSend, row.BytesSent)
			if tc.wantRead > 0 {
				require.Positive(t, row.TCPReceived)
			}
		})
	}
}

func receiveSocketResults(t *testing.T, fd int, mode string) {
	t.Helper()
	switch mode {
	case "batch":
		receiveSocketBatch(t, fd)
	case "peek":
		peek := make([]byte, peekReadLen)
		n, _, err := unix.Recvfrom(fd, peek, unix.MSG_PEEK|unix.MSG_WAITALL)
		require.NoError(t, err)
		require.Equal(t, len(peek), n)
		require.Equal(t, peekSocketPayload[:peekReadLen], string(peek))
		require.NoError(t, unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVLOWAT, len(peekSocketPayload)))
		first, second := make([]byte, peekReadLen), make([]byte, len(peekSocketPayload)-peekReadLen)
		n, err = unix.Readv(fd, [][]byte{first, second})
		require.NoError(t, err)
		require.Equal(t, len(peekSocketPayload), n)
		require.Equal(t, peekSocketPayload, string(first)+string(second))
	case "error-queue":
		receiveSocketErrorQueue(t, fd)
	case "raw":
		receiveRawTCPPacket(t, fd)
	default:
		t.Fatalf("unknown socket receive result mode %q", mode)
	}
}

func receiveSocketBatch(t *testing.T, fd int) {
	t.Helper()
	// Linux places the per-message byte result after each native msghdr.
	type mmsghdr struct {
		header unix.Msghdr
		length uint32
	}
	var messages [2]mmsghdr
	var vectors [2]unix.Iovec
	buffers := [2][]byte{make([]byte, batchFirstLen), make([]byte, len(batchSocketPayload))}
	for i, buffer := range buffers {
		vectors[i].Base = &buffer[0]
		vectors[i].SetLen(len(buffer))
		messages[i].header.Iov = &vectors[i]
		messages[i].header.SetIovlen(1)
	}
	n, _, errno := unix.Syscall6(unix.SYS_RECVMMSG, uintptr(fd), uintptr(unsafe.Pointer(&messages[0])),
		uintptr(len(messages)), unix.MSG_WAITALL, 0, 0)
	runtime.KeepAlive(vectors)
	runtime.KeepAlive(buffers)
	require.Zero(t, errno)
	require.EqualValues(t, len(messages), n)
	want := []string{batchSocketPayload[:batchFirstLen], batchSocketPayload[batchFirstLen:]}
	for i, message := range messages {
		require.EqualValues(t, len(want[i]), message.length)
		require.Equal(t, want[i], string(buffers[i][:message.length]))
	}
}

func receiveSocketErrorQueue(t *testing.T, fd int) {
	t.Helper()
	const flags = unix.SOF_TIMESTAMPING_TX_SOFTWARE | unix.SOF_TIMESTAMPING_SOFTWARE
	require.NoError(t, unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TIMESTAMPING, flags))
	writeSocketPayload(t, fd, []byte(timestampPayload))
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLERR}}
	n, err := unix.Poll(poll, 2000)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.NotZero(t, poll[0].Revents&unix.POLLERR)
	n, control, resultFlags, _, err := unix.Recvmsg(fd, make([]byte, 4096), make([]byte, 512), unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
	require.NoError(t, err)
	require.Positive(t, n, "the error-queue result must contain bytes to exclude")
	require.Positive(t, control)
	require.NotZero(t, resultFlags&unix.MSG_ERRQUEUE)
}

func receiveRawTCPPacket(t *testing.T, fd int) {
	t.Helper()
	raw, err := unix.Socket(unix.AF_INET, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.IPPROTO_TCP)
	require.NoError(t, err)
	defer unix.Close(raw)
	require.NoError(t, unix.Bind(raw, socketLoopback(unix.AF_INET)))
	require.NoError(t, unix.SetsockoptTimeval(raw, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 2}))
	writeSocketPayload(t, fd, []byte(rawSocketPayload))
	packet := make([]byte, 4096)
	for range 16 {
		n, _, err := unix.Recvfrom(raw, packet, 0)
		require.NoError(t, err)
		if bytes.Contains(packet[:n], []byte(rawSocketPayload)) {
			return
		}
	}
	t.Fatal("raw socket did not receive the worker's TCP packet")
}

func TestSocketNoCompletionHooks(t *testing.T) {
	mode := os.Getenv("NETDATA_EBPF_TEST_SOCKET_NO_COMPLETION")
	if mode != "1" && mode != "sendpage" {
		t.Skip("requires a privileged development VM with BTF and incomplete socket completion support")
	}
	_, err := os.Stat("/sys/kernel/btf/vmlinux")
	require.NoError(t, err)
	reader, err := socket.Open(true)
	if err == nil {
		reader.Close()
		t.Fatal("PID socket collection started without completion hooks")
	}
	diagnostic := strings.ToLower(err.Error())
	require.Contains(t, diagnostic, "completion")
	if mode == "sendpage" {
		require.Contains(t, diagnostic, "kernel_sendpage")
	} else {
		require.True(t, strings.Contains(diagnostic, "sock_recv_length") || strings.Contains(diagnostic, "sock_send_length"),
			"diagnostic should identify a missing completion tracepoint: %s", err)
	}

	reader, err = socket.Open(false)
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	require.NotImplements(t, (*socket.PIDMapReader)(nil), reader)
	before, err := reader.Read()
	require.NoError(t, err)
	sender, receiver := connectSocketPair(t, openSocketListener(t))
	payload := []byte{42}
	writeSocketPayload(t, sender, payload)
	got := make([]byte, len(payload))
	n, err := unix.Read(int(receiver.Fd()), got)
	require.NoError(t, err)
	require.Equal(t, len(payload), n)
	require.Equal(t, payload, got)
	after, err := reader.Read()
	require.NoError(t, err)
	require.Greater(t, after.TCPSent, before.TCPSent)
	require.Greater(t, after.TCPReceived, before.TCPReceived)
}
