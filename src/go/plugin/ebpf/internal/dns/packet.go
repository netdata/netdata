// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"strings"

	dnswire "github.com/miekg/dns"
)

const (
	ethernetHeaderSize    = 14
	vlanHeaderSize        = 4
	maxVLANTags           = 2
	ipv4HeaderSize        = 20
	ipv6HeaderSize        = 40
	udpHeaderSize         = 8
	tcpHeaderSize         = 20
	dnsHeaderSize         = 12
	dnsQuestionFieldsSize = 4 // QTYPE and QCLASS
	dnsResponseBit        = 0x8000
	dnsOpcodeMask         = 0x7800
	dnsRCodeMask          = 0x000f

	// Ethernet, two inline VLAN tags, and the maximum non-jumbo IPv6 packet.
	maxFrameSize = ethernetHeaderSize + maxVLANTags*vlanHeaderSize + ipv6HeaderSize + 65535

	protocolTCP = 6
	protocolUDP = 17
	dnsPort     = 53
)

type endpoints struct {
	source      [16]byte
	destination [16]byte
	sourcePort  uint16
	destPort    uint16
	ipVersion   uint8
	protocol    uint8
}

type transport struct {
	endpoints
	sequence, ack uint32
	flags         byte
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
		packet.sequence = binary.BigEndian.Uint32(payload[4:8])
		packet.ack = binary.BigEndian.Uint32(payload[8:12])
		packet.flags = payload[13]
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
		t.observeMessage(&packet, payload, now, nil)
		return
	}

	t.observeTCP(&packet, payload, now)
}

func (t *tracker) observeMessage(packet *transport, message []byte, now uint64, conn *tcpConnection) {
	if len(message) < dnsHeaderSize || binary.BigEndian.Uint16(message[4:6]) != 1 {
		return
	}
	flags := binary.BigEndian.Uint16(message[2:4])
	if flags&dnsOpcodeMask != 0 {
		return
	}
	isResponse := flags&dnsResponseBit != 0
	server, client, serverPort, clientPort := packet.destination, packet.source, packet.destPort, packet.sourcePort
	if isResponse {
		server, client, serverPort, clientPort = client, server, clientPort, serverPort
	}
	if serverPort != dnsPort {
		return
	}
	name, offset, err := dnswire.UnpackDomainName(message, dnsHeaderSize)
	if err != nil || len(message)-offset < dnsQuestionFieldsSize ||
		binary.BigEndian.Uint16(message[offset+2:]) != dnswire.ClassINET {
		return
	}

	// The decoder renders non-ASCII bytes as decimal escapes. Lowercase
	// its ASCII output while preserving escapes and label boundaries.
	key := questionKey{
		server:     server,
		client:     client,
		domain:     strings.ToLower(name),
		clientPort: clientPort,
		id:         binary.BigEndian.Uint16(message),
		queryType:  binary.BigEndian.Uint16(message[offset:]),
		protocol:   packet.protocol,
		ipVersion:  packet.ipVersion,
	}
	if packet.protocol == protocolTCP && conn == nil {
		// At the direction limit, a packet-aligned query can still own a
		// connection until its reply or timeout.
		conn = t.tcp.lookupConnection(packet.endpoints)
		if conn == nil {
			if isResponse || len(t.pending) == pendingLimit {
				return
			}
			conn = t.tcp.newConnection(packet.endpoints)
		}
	}
	key.connection = conn
	if isResponse {
		t.respond(key, now, flags&dnsRCodeMask)
		return
	}
	t.query(key, now)
}
