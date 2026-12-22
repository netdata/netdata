// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// ipFamily is what differs between scanning a UDP port over IPv4 and IPv6.
type ipFamily struct {
	udpNetwork      string
	icmpNetwork     string
	headerLen       int
	portUnreachable icmp.Type
}

var (
	ipv4Family = ipFamily{
		udpNetwork:      "udp4",
		icmpNetwork:     "ip4:icmp",
		headerLen:       ipv4.HeaderLen,
		portUnreachable: ipv4.ICMPTypeDestinationUnreachable,
	}
	ipv6Family = ipFamily{
		udpNetwork:      "udp6",
		icmpNetwork:     "ip6:ipv6-icmp",
		headerLen:       ipv6.HeaderLen,
		portUnreachable: ipv6.ICMPTypeDestinationUnreachable,
	}
)

// scanUDPPort sends an empty UDP packet to the address. The port is closed when an ICMP Destination Unreachable message
// comes back, and is assumed to be open when nothing does: nmap reports the same states as "closed" and "open|filtered".
func scanUDPPort(address string, timeout time.Duration) (open bool, err error) {
	raddr, err := net.ResolveUDPAddr("udp", address)
	if err != nil {
		return false, fmt.Errorf("failed to resolve UDP address: %w", err)
	}

	family := ipv6Family
	if raddr.IP.To4() != nil {
		family = ipv4Family
	}

	udpConn, err := net.DialUDP(family.udpNetwork, nil, raddr)
	if err != nil {
		return false, fmt.Errorf("failed to open UDP connection to '%s': %w", raddr.String(), err)
	}
	defer func() { _ = udpConn.Close() }()

	// Listen before sending, so that the reply cannot be missed.
	icmpConn, err := icmp.ListenPacket(family.icmpNetwork, "")
	if err != nil {
		return false, fmt.Errorf("failed to listen for ICMP packets: %w", err)
	}
	defer func() { _ = icmpConn.Close() }()

	if _, err = udpConn.Write([]byte{}); err != nil {
		return false, fmt.Errorf("failed to send UDP packet: %w", err)
	}

	if err := icmpConn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return false, fmt.Errorf("failed to set read deadline on ICMP connection: %w", err)
	}

	localPort := udpConn.LocalAddr().(*net.UDPAddr).Port
	unreachable, err := family.waitPortUnreachable(icmpConn, uint16(localPort))
	return !unreachable, err
}

// waitPortUnreachable reports whether the packet sent from localPort was answered with an ICMP Destination Unreachable
// message before the read deadline of the connection.
func (f ipFamily) waitPortUnreachable(conn net.PacketConn, localPort uint16) (bool, error) {
	buf := make([]byte, 1500)

	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			var netErr net.Error
			if errors.As(err, &netErr) && netErr.Timeout() {
				return false, nil
			}
			return false, fmt.Errorf("failed to read ICMP packet: %w", err)
		}
		if n == 0 {
			continue
		}

		// The connection receives every ICMP message that arrives at this host.
		port, ok, err := f.unreachableSourcePort(buf[:n])
		if err != nil {
			return false, err
		}
		if ok && port == localPort {
			return true, nil
		}
	}
}

// unreachableSourcePort returns the source port of the packet that an ICMP Destination Unreachable message is about.
// ok is false for other ICMP messages.
func (f ipFamily) unreachableSourcePort(packet []byte) (port uint16, ok bool, err error) {
	msg, err := icmp.ParseMessage(f.portUnreachable.Protocol(), packet)
	if err != nil {
		return 0, false, fmt.Errorf("failed to parse ICMP message: %w", err)
	}
	if msg.Type != f.portUnreachable {
		return 0, false, nil
	}
	body, ok := msg.Body.(*icmp.DstUnreach)
	if !ok {
		return 0, false, nil
	}

	// The message quotes the start of the packet: the IP header, then the UDP header, which starts with the source port.
	const udpHeaderLen = 8
	if minLen := f.headerLen + udpHeaderLen; len(body.Data) < minLen {
		return 0, false, fmt.Errorf("ICMP message too short: want %d got %d", minLen, len(body.Data))
	}

	return binary.BigEndian.Uint16(body.Data[f.headerLen:]), true, nil
}

// isICMPNotPermitted tells whether the plugin may not listen for ICMP packets. Sending can fail with the same error when
// a firewall drops the packet, which is not permanent.
func isICMPNotPermitted(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "listen" && errors.Is(opErr, syscall.EPERM)
}
