// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package pinger

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Linux refuses a send to a broadcast address with EACCES until the socket
// has SO_BROADCAST. pro-bing sets the flag and logs the retry, so a nil
// pro-bing logger crashed the whole process here. Only unprivileged sockets
// lack the flag: Go sets it on the raw sockets it creates.
func TestProbe_UnprivilegedBroadcastDestination(t *testing.T) {
	client, err := New(Config{
		Probe: ProbeConfig{
			Network:  "ip",
			Packets:  1,
			Interval: confopt.Duration(10 * time.Millisecond),
			Timeout:  200 * time.Millisecond,
		},
	}, logger.NewWithWriter(nil))
	require.NoError(t, err)

	sample, err := client.Probe(context.Background(), "127.255.255.255")
	if icmpSocketNotPermitted(err) {
		t.Skipf("unprivileged ICMP sockets are not permitted (net.ipv4.ping_group_range): %v", err)
	}
	require.NoError(t, err)
	assert.Equal(t, int64(1), sample.PacketsSent)
}

// A test namespace with a 9000-byte loopback MTU exercises both sides of
// the jumbo boundary. Ordinary Linux loopback usually fits all IPv4 payloads.
func TestProbe_LoopbackMTU(t *testing.T) {
	iface, err := net.InterfaceByName("lo")
	require.NoError(t, err)
	const headers = 20 + 8
	for name, tc := range map[string]struct {
		payload  int
		rejected bool
	}{
		"fits":               {payload: min(8972, iface.MTU-headers)},
		"one byte too large": {payload: iface.MTU - headers + 1, rejected: true},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.payload < DefaultPayloadSize || tc.payload > 65507 {
				t.Skipf("loopback MTU %d puts this case outside the supported payload range", iface.MTU)
			}
			client, err := New(Config{
				Probe: ProbeConfig{Network: "ip4", Packets: 1, Interval: confopt.Duration(50 * time.Millisecond), Timeout: time.Second},
				Echo:  &EchoConfig{PayloadSize: tc.payload, DoNotFragment: true},
			}, nil)
			require.NoError(t, err)
			sample, err := client.Probe(t.Context(), "127.0.0.1")
			if icmpSocketNotPermitted(err) {
				t.Skipf("unprivileged ICMP sockets are not permitted: %v", err)
			}
			require.NoError(t, err)
			if tc.rejected {
				assert.Equal(t, int64(1), sample.LocalMTUErrors)
				assert.Zero(t, sample.PacketsSent)
				assert.Zero(t, sample.PacketsRecv)
			} else {
				assert.Zero(t, sample.LocalMTUErrors)
				assert.Equal(t, int64(1), sample.PacketsSent)
				assert.Equal(t, int64(1), sample.PacketsRecv)
			}
		})
	}
}

func icmpSocketNotPermitted(err error) bool {
	var sysErr *os.SyscallError
	return errors.As(err, &sysErr) && sysErr.Syscall == "socket" &&
		(errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM))
}
