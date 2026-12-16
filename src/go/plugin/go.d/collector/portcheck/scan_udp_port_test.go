// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"encoding/binary"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

func TestScanUDPPort(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1"} {
		t.Run(host, func(t *testing.T) {
			conn, err := net.ListenPacket("udp", net.JoinHostPort(host, "0"))
			if err != nil {
				t.Skipf("no %s on this host: %v", host, err)
			}
			defer func() { _ = conn.Close() }()
			address := conn.LocalAddr().String()

			open, err := scanUDPPort(address, 200*time.Millisecond)
			if isICMPNotPermitted(err) {
				t.Skip("listening for ICMP packets is not permitted")
			}
			require.NoError(t, err)
			assert.True(t, open)

			require.NoError(t, conn.Close())
			open, err = scanUDPPort(address, 5*time.Second)
			require.NoError(t, err)
			assert.False(t, open)
		})
	}
}

func TestIPFamily_WaitPortUnreachable(t *testing.T) {
	const localPort = 50_000

	families := map[string]struct {
		ipFamily
		echoReply icmp.Type
	}{
		"IPv4": {ipFamily: ipv4Family, echoReply: ipv4.ICMPTypeEchoReply},
		"IPv6": {ipFamily: ipv6Family, echoReply: ipv6.ICMPTypeEchoReply},
	}

	for name, family := range families {
		unreachable := func(sourcePort uint16) []byte {
			quoted := make([]byte, family.headerLen+8)
			binary.BigEndian.PutUint16(quoted[family.headerLen:], sourcePort)
			return marshalICMP(t, family.portUnreachable, &icmp.DstUnreach{
				Data: quoted,
			})
		}
		echoReply := marshalICMP(t, family.echoReply, &icmp.Echo{
			Data: make([]byte, 64),
		})

		tests := map[string]struct {
			packets [][]byte
			readErr error
			want    bool
			wantErr bool
		}{
			"reply to the packet":      {packets: [][]byte{unreachable(localPort)}, want: true},
			"reply after other ones":   {packets: [][]byte{echoReply, unreachable(1), unreachable(localPort)}, want: true},
			"replies to other packets": {packets: [][]byte{unreachable(1), unreachable(localPort + 1)}},
			"no reply":                 {},
			"read error":               {readErr: net.ErrClosed, wantErr: true},
			"malformed message":        {packets: [][]byte{{1}}, wantErr: true},
			"truncated quote": {
				packets: [][]byte{marshalICMP(t, family.portUnreachable, &icmp.DstUnreach{
					Data: make([]byte, 8),
				})},
				wantErr: true,
			},
		}

		for testName, test := range tests {
			t.Run(name+"/"+testName, func(t *testing.T) {
				conn := &fakePacketConn{
					packets: test.packets,
					err:     test.readErr,
				}

				got, err := family.waitPortUnreachable(conn, localPort)

				if test.wantErr {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, test.want, got)
			})
		}
	}
}

func TestIsICMPNotPermitted(t *testing.T) {
	tests := map[string]struct {
		err  error
		want bool
	}{
		"listening is not permitted": {err: errICMPNotPermitted, want: true},
		"listening fails for another reason": {err: &net.OpError{
			Op:  "listen",
			Err: os.NewSyscallError("socket", syscall.EMFILE),
		}},
		"sending is blocked by a firewall": {err: &net.OpError{
			Op:  "write",
			Err: os.NewSyscallError("write", syscall.EPERM),
		}},
		"another error": {err: errors.New("unavailable")},
		"no error":      {},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, isICMPNotPermitted(test.err))
		})
	}
}

func marshalICMP(t *testing.T, typ icmp.Type, body icmp.MessageBody) []byte {
	t.Helper()
	msg := icmp.Message{
		Type: typ,
		Body: body,
	}
	packet, err := msg.Marshal(nil)
	require.NoError(t, err)
	return packet
}

// fakePacketConn returns the packets in order, then err or a timeout.
type fakePacketConn struct {
	net.PacketConn
	packets [][]byte
	err     error
}

func (c *fakePacketConn) ReadFrom(buf []byte) (int, net.Addr, error) {
	if len(c.packets) > 0 {
		n := copy(buf, c.packets[0])
		c.packets = c.packets[1:]
		return n, nil, nil
	}
	if c.err != nil {
		return 0, nil, c.err
	}
	return 0, nil, os.ErrDeadlineExceeded
}
