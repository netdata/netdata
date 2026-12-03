// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

// Linux UAPI struct tcp_zerocopy_receive from linux/tcp.h.
type tcpZeroCopyReceive struct {
	address       uint64
	length        uint32
	recvSkipHint  uint32
	inq           uint32
	err           int32
	copybufAddr   uint64
	copybufLen    int32
	flags         uint32
	msgControl    uint64
	msgControllen uint64
	msgFlags      uint32
	reserved      uint32
}

func TestSocketZeroCopyReceive(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_ZEROCOPY") != "1" {
		t.Skip("requires a privileged development VM with TCP_ZEROCOPY_RECEIVE")
	}
	for _, mode := range []string{"copy-buffer", "copyout-failure", "mapped-page", "mapped-page-legacy", "mapped-page-legacy-copyout-failure"} {
		t.Run(mode, func(t *testing.T) {
			mapped := strings.HasPrefix(mode, "mapped-page")
			if mapped && os.Getenv("NETDATA_EBPF_TEST_SOCKET_ZEROCOPY_MMAP") != "1" {
				t.Skip("requires a guest where loopback preserves a page-backed skb fragment")
			}
			client, server := openLoopbackTCPPair(t)
			r, err := socket.Open(true)
			require.NoError(t, err)
			defer r.Close()
			pids, ok := r.(socket.PIDMapReader)
			require.True(t, ok)

			size := tcpPayload
			if mapped {
				size = os.Getpagesize()
				sendTCPPage(t, int(client.Fd()), size)
			} else {
				transferWorkloadTCP(t, int(client.Fd()), false)
			}
			pid := runSocketPIDWorker(t, "zerocopy/"+mode, server)
			got, err := pids.ReadPID(pid)
			wantBytes := size
			if strings.HasSuffix(mode, "copyout-failure") {
				if err != nil {
					require.ErrorIs(t, err, unix.ENOENT, "TCP_ZEROCOPY_RECEIVE worker TGID %d", pid)
				}
				wantBytes = 0
			} else {
				require.NoError(t, err, "TCP_ZEROCOPY_RECEIVE worker TGID %d", pid)
			}
			t.Logf("TCP_ZEROCOPY_RECEIVE worker TGID %d: %+v", pid, got)
			require.EqualValues(t, wantBytes, got.BytesReceived)
			require.Zero(t, got.BytesSent)
		})
	}
}

func sendTCPPage(t *testing.T, fd, size int) {
	t.Helper()
	// The pipe allocates the page in the kernel. Splice passes it to TCP
	// as a page fragment that the receiver can map.
	pipe := workloadPipe(t)
	n, err := unix.Write(pipe[1], bytes.Repeat([]byte{42}, size))
	require.NoError(t, err)
	require.Equal(t, size, n)
	moved, err := unix.Splice(pipe[0], nil, fd, nil, size, 0)
	require.NoError(t, err)
	require.EqualValues(t, size, moved)
}

func receiveTCPZeroCopy(t *testing.T, fd int, mode string) {
	t.Helper()
	mapped := strings.HasPrefix(mode, "mapped-page")
	page := os.Getpagesize()
	mapFD, prot, flags := -1, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS
	if mapped {
		mapFD, prot, flags = fd, unix.PROT_READ, unix.MAP_SHARED
	}
	buf, err := unix.Mmap(mapFD, 0, page, prot, flags)
	require.NoError(t, err)
	defer func() { require.NoError(t, unix.Munmap(buf)) }()

	size := tcpPayload
	var zc tcpZeroCopyReceive
	address := uint64(uintptr(unsafe.Pointer(&buf[0])))
	if mapped {
		size = page
		zc.address = address
		zc.length = uint32(size)
	} else {
		zc.copybufAddr = address
		zc.copybufLen = int32(size)
	}
	optlen := uint32(unsafe.Sizeof(zc))
	if strings.HasPrefix(mode, "mapped-page-legacy") {
		// The original ABI ends at recv_skip_hint.
		optlen = uint32(unsafe.Offsetof(zc.inq))
	}
	// No recvmsg or read call is made on this socket. The TCP cleanup
	// probe can still fire inside getsockopt and count a cleanup call.
	if strings.HasSuffix(mode, "copyout-failure") {
		opt, err := unix.Mmap(-1, 0, page, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
		require.NoError(t, err)
		defer func() { require.NoError(t, unix.Munmap(opt)) }()
		option := (*tcpZeroCopyReceive)(unsafe.Pointer(&opt[0]))
		*option = zc
		require.NoError(t, unix.Mprotect(opt, unix.PROT_READ))
		// The kernel can import optval and transfer the payload, but writing
		// the result back to optval must fail.
		require.Equal(t, unix.EFAULT, getTCPZeroCopy(fd, option, optlen))
	} else {
		errno := getTCPZeroCopy(fd, &zc, optlen)
		require.Zero(t, errno, "getsockopt(TCP_ZEROCOPY_RECEIVE): %v", errno)
		require.Zero(t, zc.err)
		require.Zero(t, zc.recvSkipHint)
		if mapped {
			require.EqualValues(t, size, zc.length, "kernel did not map the payload")
			require.Zero(t, zc.copybufLen)
		} else {
			require.Zero(t, zc.length)
			require.EqualValues(t, size, zc.copybufLen, "kernel did not copy the payload")
		}
	}
	require.Equal(t, bytes.Repeat([]byte{42}, size), buf[:size])
	queued, err := unix.IoctlGetInt(fd, unix.TIOCINQ)
	require.NoError(t, err)
	require.Zero(t, queued, "TCP_ZEROCOPY_RECEIVE must consume the payload")
}

func getTCPZeroCopy(fd int, option *tcpZeroCopyReceive, optlen uint32) unix.Errno {
	_, _, errno := unix.Syscall6(unix.SYS_GETSOCKOPT, uintptr(fd), unix.IPPROTO_TCP, unix.TCP_ZEROCOPY_RECEIVE,
		uintptr(unsafe.Pointer(option)), uintptr(unsafe.Pointer(&optlen)), 0)
	return errno
}
