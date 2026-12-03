// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	ethernetHeaderSize = 14
	vlanHeaderSize     = 4
	maxVLANTags        = 2
	ipv4HeaderSize     = 20
	ipv6HeaderSize     = 40
	udpHeaderSize      = 8
	tcpHeaderSize      = 20
	dnsHeaderSize      = 12

	// Ethernet, two inline VLAN tags, and the maximum non-jumbo IPv6 packet.
	maxFrameSize = ethernetHeaderSize + maxVLANTags*vlanHeaderSize + ipv6HeaderSize + 65535

	protocolTCP = 6
	protocolUDP = 17
	dnsPort     = 53
)

type transport struct {
	source      [16]byte
	destination [16]byte
	sourcePort  uint16
	destPort    uint16
	ipVersion   uint8
	protocol    uint8
}

func parseTransport(frame []byte) (transport, []byte, bool) {
	var packet transport
	if len(frame) < ethernetHeaderSize {
		return packet, nil, false
	}
	ethertype := binary.BigEndian.Uint16(frame[12:14])
	payload := frame[ethernetHeaderSize:]
	for range maxVLANTags {
		if ethertype != 0x8100 && ethertype != 0x88a8 {
			break
		}
		if len(payload) < vlanHeaderSize {
			return packet, nil, false
		}
		ethertype = binary.BigEndian.Uint16(payload[2:4])
		payload = payload[vlanHeaderSize:]
	}

	switch ethertype {
	case 0x0800:
		if len(payload) < ipv4HeaderSize || payload[0]>>4 != 4 {
			return packet, nil, false
		}
		ihl := int(payload[0]&15) * 4
		total := int(binary.BigEndian.Uint16(payload[2:4]))
		if ihl < ipv4HeaderSize || total < ihl || total > len(payload) {
			return packet, nil, false
		}
		if binary.BigEndian.Uint16(payload[6:8])&0x3fff != 0 {
			return packet, nil, false
		}
		packet.ipVersion = 4
		packet.protocol = payload[9]
		copy(packet.source[:4], payload[12:16])
		copy(packet.destination[:4], payload[16:20])
		payload = payload[ihl:total]
	case 0x86dd:
		if len(payload) < ipv6HeaderSize || payload[0]>>4 != 6 {
			return packet, nil, false
		}
		total := ipv6HeaderSize + int(binary.BigEndian.Uint16(payload[4:6]))
		if total > len(payload) {
			return packet, nil, false
		}
		packet.ipVersion = 6
		packet.protocol = payload[6]
		copy(packet.source[:], payload[8:24])
		copy(packet.destination[:], payload[24:40])
		payload = payload[ipv6HeaderSize:total]
	default:
		return packet, nil, false
	}

	var dnsPayload []byte
	switch packet.protocol {
	case protocolUDP:
		if len(payload) < udpHeaderSize {
			return packet, nil, false
		}
		length := int(binary.BigEndian.Uint16(payload[4:6]))
		if length < udpHeaderSize || length > len(payload) {
			return packet, nil, false
		}
		dnsPayload = payload[udpHeaderSize:length]
	case protocolTCP:
		if len(payload) < tcpHeaderSize {
			return packet, nil, false
		}
		dataOffset := int(payload[12]>>4) * 4
		if dataOffset < tcpHeaderSize || dataOffset > len(payload) {
			return packet, nil, false
		}
		dnsPayload = payload[dataOffset:]
	default:
		return packet, nil, false
	}

	packet.sourcePort = binary.BigEndian.Uint16(payload)
	packet.destPort = binary.BigEndian.Uint16(payload[2:4])
	return packet, dnsPayload, packet.sourcePort == dnsPort || packet.destPort == dnsPort
}

func (t *tracker) observeFrame(frame []byte, now uint64) {
	t.expire(now)
	packet, payload, ok := parseTransport(frame)
	if !ok {
		return
	}
	if packet.protocol == protocolUDP {
		t.observeMessage(packet, payload, now)
		return
	}

	// Start at the packet's candidate framing boundary. An incomplete frame
	// ends parsing here. Looking for a new length prefix inside its payload
	// would treat arbitrary stream bytes as messages.
	for len(payload) >= 2 {
		length := int(binary.BigEndian.Uint16(payload))
		payload = payload[2:]
		if length < dnsHeaderSize || length > len(payload) {
			return
		}
		t.observeMessage(packet, payload[:length], now)
		payload = payload[length:]
	}
}

func (t *tracker) observeMessage(packet transport, message []byte, now uint64) {
	if len(message) < dnsHeaderSize || binary.BigEndian.Uint16(message[4:6]) != 1 {
		return
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(message)
	if err != nil || header.OpCode != 0 {
		return
	}
	server, client, serverPort, clientPort := packet.destination, packet.source, packet.destPort, packet.sourcePort
	if header.Response {
		server, client, serverPort, clientPort = client, server, clientPort, serverPort
	}
	if serverPort != dnsPort {
		return
	}
	question, err := parser.Question()
	if err != nil || question.Class != dnsmessage.ClassINET {
		return
	}

	// DNS names are ASCII case insensitive. Preserve other label bytes in
	// the correlation key and sanitize only the eventual display name.
	name := question.Name.Data[:question.Name.Length]
	if len(name) > 1 {
		name = name[:len(name)-1]
	}
	for i, c := range name {
		if 'A' <= c && c <= 'Z' {
			name[i] = c + ('a' - 'A')
		}
	}
	key := questionKey{
		server:     server,
		client:     client,
		domain:     string(name),
		clientPort: clientPort,
		id:         header.ID,
		queryType:  uint16(question.Type),
		protocol:   packet.protocol,
		ipVersion:  packet.ipVersion,
	}
	if header.Response {
		t.respond(key, now, uint16(header.RCode))
		return
	}
	t.query(key, now)
}
