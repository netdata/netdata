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

// One unfragmented echo to the loopback address: the largest payload the loopback MTU
// carries is sent, one byte more is rejected before it leaves the host. A standard
// loopback (MTU 65536) fits every IPv4 payload, so the IPv4 rejection case runs only on
// a lower loopback MTU; the larger IPv6 header leaves room for it everywhere.
func TestProbe_LoopbackMTU(t *testing.T) {
	lo, err := net.InterfaceByName("lo")
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		network  string
		addr     string
		headers  int
		rejected bool
	}{
		"ipv4 largest payload":    {network: "ip4", addr: "127.0.0.1", headers: 20 + 8},
		"ipv4 one byte too large": {network: "ip4", addr: "127.0.0.1", headers: 20 + 8, rejected: true},
		"ipv6 largest payload":    {network: "ip6", addr: "::1", headers: 40 + 8},
		"ipv6 one byte too large": {network: "ip6", addr: "::1", headers: 40 + 8, rejected: true},
	} {
		t.Run(name, func(t *testing.T) {
			if !hasAddr(t, lo, tc.addr) {
				t.Skipf("%s has no %s address", lo.Name, tc.addr)
			}
			largest := lo.MTU - tc.headers
			payload := min(largest, maxPayloadSize)
			if tc.rejected {
				payload = largest + 1
				if payload > maxPayloadSize {
					t.Skipf("the %d-byte loopback MTU fits every %s payload", lo.MTU, tc.network)
				}
			}

			client, err := New(Config{
				Probe: ProbeConfig{
					Network:  tc.network,
					Packets:  1,
					Interval: confopt.Duration(50 * time.Millisecond),
					Timeout:  time.Second,
				},
				Echo: &EchoConfig{
					PayloadSize:   payload,
					DoNotFragment: true,
				},
			}, nil)
			require.NoError(t, err)

			sample, err := client.Probe(t.Context(), tc.addr)
			if icmpSocketNotPermitted(err) {
				t.Skipf("unprivileged ICMP sockets are not permitted: %v", err)
			}
			require.NoError(t, err)

			type outcome struct{ localMTUErrors, sent, received int64 }
			want := outcome{sent: 1, received: 1}
			if tc.rejected {
				want = outcome{localMTUErrors: 1}
			}
			assert.Equal(t, want, outcome{sample.LocalMTUErrors, sample.PacketsSent, sample.PacketsRecv})
		})
	}
}

func hasAddr(t *testing.T, iface *net.Interface, ip string) bool {
	t.Helper()
	addrs, err := iface.Addrs()
	require.NoError(t, err)
	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok && ipNet.IP.Equal(net.ParseIP(ip)) {
			return true
		}
	}
	return false
}

func icmpSocketNotPermitted(err error) bool {
	var sysErr *os.SyscallError
	return errors.As(err, &sysErr) && sysErr.Syscall == "socket" &&
		(errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM))
}
