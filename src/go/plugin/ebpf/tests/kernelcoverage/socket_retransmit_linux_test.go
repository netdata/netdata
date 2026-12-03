// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

func TestSocketRetransmits(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_RETRANSMITS") != "1" {
		t.Skip("requires a privileged development VM with network namespaces and netem")
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.v", "-test.run=^TestSocketPIDWorker$")
	cmd.Env = append(os.Environ(), socketPIDWorker+"=retransmit")
	// netem affects the whole link. Keep it on this worker's own loopback.
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Logf("%s", out)
}

func runSocketRetransmitWorkload(t *testing.T) {
	t.Helper()
	initial, err := os.Readlink("/proc/1/ns/net")
	require.NoError(t, err)
	current, err := os.Readlink("/proc/self/ns/net")
	require.NoError(t, err)
	require.NotEqual(t, initial, current, "packet loss must run on private loopback")
	// TCP_INFO also counts tail-loss probes, which use __tcp_retransmit_skb
	// directly. Exercise the retransmission timer and its tcp_retransmit_skb
	// entry with tail-loss probes disabled in this namespace.
	require.NoError(t, os.WriteFile("/proc/sys/net/ipv4/tcp_early_retrans", []byte("0\n"), 0600))
	control := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_UDP)
	defer unix.Close(control)
	lo, err := unix.NewIfreq("lo")
	require.NoError(t, err)
	require.NoError(t, unix.IoctlIfreq(control, unix.SIOCGIFFLAGS, lo))
	lo.SetUint16(lo.Uint16() | unix.IFF_UP)
	require.NoError(t, unix.IoctlIfreq(control, unix.SIOCSIFFLAGS, lo))

	client, server := openLoopbackTCPPair(t)
	fd := int(client.Fd())
	r, err := socket.Open(true)
	require.NoError(t, err)
	defer r.Close()
	pids, ok := r.(socket.PIDMapReader)
	require.True(t, ok)

	beforeHost, err := r.Read()
	require.NoError(t, err)
	beforeTCP, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	require.NoError(t, err)
	runSocketTC(t, "qdisc", "add", "dev", "lo", "root", "netem", "loss", "100%")
	transferWorkloadTCP(t, fd, false)

	// A second process holds the same established socket while its TCP_INFO
	// retransmission count advances. It performs no TCP sends or receives.
	holder := runSocketPIDWorker(t, "retransmit-holder", client)
	afterTCP, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	require.NoError(t, err)
	afterHost, err := r.Read()
	require.NoError(t, err)
	require.Greater(t, afterTCP.Total_retrans, beforeTCP.Total_retrans)
	retransmits := afterTCP.Total_retrans - beforeTCP.Total_retrans
	t.Logf("TCP_INFO retransmits: %d, host retransmit calls: %d", retransmits, afterHost.TCPRetransmits-beforeHost.TCPRetransmits)
	require.GreaterOrEqual(t, afterHost.TCPRetransmits, beforeHost.TCPRetransmits+uint64(retransmits))

	sender, err := pids.ReadPID(uint32(os.Getpid()))
	require.NoError(t, err)
	require.Equal(t, socket.PIDSnapshot{BytesSent: tcpPayload, TCPSent: 1}, sender)
	_, err = pids.ReadPID(holder)
	require.ErrorIs(t, err, unix.ENOENT, "socket holder performed no accounted I/O")

	runSocketTC(t, "qdisc", "del", "dev", "lo", "root")
	require.NoError(t, unix.SetsockoptTimeval(int(server.Fd()), unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: 8}))
	readWorkloadTCP(t, int(server.Fd()), false)
}

func runSocketTC(t *testing.T, args ...string) {
	t.Helper()
	// The namespace exits with this process, including if setup fails.
	cmd := exec.CommandContext(t.Context(), "tc", args...)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "tc %v: %s", args, out)
}

func waitForSocketRetransmit(t *testing.T, fd int) {
	t.Helper()
	before, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	require.NoError(t, err)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		after, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
		if assert.NoError(c, err) {
			assert.Greater(c, after.Total_retrans, before.Total_retrans)
		}
	}, 5*time.Second, 25*time.Millisecond)
}
