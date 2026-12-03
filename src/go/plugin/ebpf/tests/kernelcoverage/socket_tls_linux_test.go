// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"encoding/binary"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/socket"
)

const (
	tlsTx = 1
	tlsRx = 2
)

func TestSocketTLS(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SOCKET_TLS") != "1" {
		t.Skip("requires a privileged development VM with kernel TLS")
	}
	for _, tc := range []struct {
		name   string
		splice bool
	}{
		{"TLS", false},
		{"TLS-splice", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := openLoopbackTCPPair(t)
			setWorkloadTLS(t, int(client.Fd()), tlsTx)
			setWorkloadTLS(t, int(server.Fd()), tlsRx)
			r, err := socket.Open(true)
			require.NoError(t, err)
			defer r.Close()
			pids, ok := r.(socket.PIDMapReader)
			require.True(t, ok)

			senderPID := runSocketPIDWorker(t, tc.name+"/send", client)
			receiverPID := runSocketPIDWorker(t, tc.name+"/receive", server)
			sender, err := pids.ReadPID(senderPID)
			require.NoError(t, err, "kTLS sender TGID %d", senderPID)
			receiver, err := pids.ReadPID(receiverPID)
			require.NoError(t, err, "kTLS receiver TGID %d", receiverPID)
			t.Logf("kTLS sender TGID %d: %+v", senderPID, sender)
			t.Logf("kTLS receiver TGID %d: %+v", receiverPID, receiver)
			require.Equal(t, tcpPayloadSize(tc.splice), sender.BytesSent)
			require.Zero(t, sender.BytesReceived)
			require.Equal(t, tcpPayloadSize(tc.splice), receiver.BytesReceived)
			require.Zero(t, receiver.BytesSent)
		})
	}
}

func setWorkloadTLS(t *testing.T, fd, direction int) {
	t.Helper()
	const (
		tls12           = 0x0303
		tlsAESGCM128    = 51
		tlsInfoSize     = 4
		tlsIVSize       = 8
		tlsKeySize      = 16
		tlsSaltSize     = 4
		tlsSequenceSize = 8
	)
	// Linux uapi/linux/tls.h tls12_crypto_info_aes_gcm_128. Both endpoints
	// use the same test-only key, IV, salt and initial sequence number.
	var crypto [tlsInfoSize + tlsIVSize + tlsKeySize + tlsSaltSize + tlsSequenceSize]byte
	binary.NativeEndian.PutUint16(crypto[:2], tls12)
	binary.NativeEndian.PutUint16(crypto[2:4], tlsAESGCM128)
	require.NoError(t, unix.SetsockoptString(fd, unix.IPPROTO_TCP, unix.TCP_ULP, "tls"), "enable kernel TLS")
	require.NoError(t, unix.SetsockoptString(fd, unix.SOL_TLS, direction, string(crypto[:])), "configure kernel TLS")
}

func runSocketTLSWorker(t *testing.T, fd int, role string, splice bool) {
	t.Helper()
	switch role {
	case "send":
		transferWorkloadTCP(t, fd, splice)
	case "receive":
		readWorkloadTCP(t, fd, splice)
	default:
		t.Fatalf("unknown TLS worker role %q", role)
	}
}

func openLoopbackTCPPair(t *testing.T) (client, server *os.File) {
	t.Helper()
	listener := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	defer unix.Close(listener)
	require.NoError(t, unix.Bind(listener, socketLoopback(unix.AF_INET)))
	require.NoError(t, unix.Listen(listener, 1))
	dest, err := unix.Getsockname(listener)
	require.NoError(t, err)

	fd := openWorkloadSocket(t, unix.AF_INET, unix.IPPROTO_TCP)
	client = os.NewFile(uintptr(fd), "socket-pid-client")
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, unix.Connect(fd, dest))

	fd, _, err = unix.Accept4(listener, unix.SOCK_CLOEXEC)
	require.NoError(t, err)
	server = os.NewFile(uintptr(fd), "socket-pid-server")
	t.Cleanup(func() { _ = server.Close() })
	return client, server
}
