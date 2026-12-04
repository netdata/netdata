// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

var (
	clientIPv4 = [16]byte{192, 0, 2, 1}
	serverIPv4 = [16]byte{192, 0, 2, 53}
	clientIPv6 = [16]byte{0x20, 1, 0x0d, 0xb8, 15: 1}
	serverIPv6 = [16]byte{0x20, 1, 0x0d, 0xb8, 15: 53}
)

type testLink struct {
	client    [16]byte
	server    [16]byte
	ipVersion uint8
	protocol  uint8
	vlan      bool
	ipOptions bool
}

func (l testLink) frame(payload []byte, response bool) []byte {
	const ephemeral = 12345
	sourceIP, destIP := l.client, l.server
	sourcePort, destPort := uint16(ephemeral), uint16(53)
	if response {
		sourceIP, destIP = destIP, sourceIP
		sourcePort, destPort = destPort, sourcePort
	}

	transportSize := 8
	if l.protocol == protocolTCP {
		transportSize = 24
	}
	l4 := make([]byte, transportSize, transportSize+len(payload))
	binary.BigEndian.PutUint16(l4, sourcePort)
	binary.BigEndian.PutUint16(l4[2:], destPort)
	if l.protocol == protocolUDP {
		binary.BigEndian.PutUint16(l4[4:], uint16(transportSize+len(payload)))
	} else {
		l4[12] = byte(transportSize/4) << 4
	}
	l4 = append(l4, payload...)

	headerSize := 20
	ethertype := uint16(0x0800)
	if l.ipVersion == 6 {
		headerSize = 40
		ethertype = 0x86dd
	} else if l.ipOptions {
		headerSize += 4
	}
	ip := make([]byte, headerSize, headerSize+len(l4))
	if l.ipVersion == 4 {
		ip[0] = 0x40 | byte(headerSize/4)
		ip[9] = l.protocol
		binary.BigEndian.PutUint16(ip[2:], uint16(headerSize+len(l4)))
		copy(ip[12:16], sourceIP[:4])
		copy(ip[16:20], destIP[:4])
	} else {
		ip[0] = 0x60
		ip[6] = l.protocol
		binary.BigEndian.PutUint16(ip[4:], uint16(len(l4)))
		copy(ip[8:24], sourceIP[:])
		copy(ip[24:40], destIP[:])
	}
	ip = append(ip, l4...)

	frame := make([]byte, 12, 22+len(ip))
	if l.vlan {
		frame = append(frame, 0x88, 0xa8, 0x00, 0x0a, 0x81, 0x00, 0x00, 0x0b)
	}
	frame = binary.BigEndian.AppendUint16(frame, ethertype)
	return append(frame, ip...)
}

func dnsMessage(tb testing.TB, id uint16, domain string, qtype dnsmessage.Type, response bool, rcode dnsmessage.RCode) []byte {
	tb.Helper()
	msg := dnsmessage.Message{
		Header: dnsmessage.Header{
			ID:       id,
			Response: response,
			RCode:    rcode,
		},
		Questions: []dnsmessage.Question{{
			Name:  dnsmessage.MustNewName(domain),
			Type:  qtype,
			Class: dnsmessage.ClassINET,
		}},
	}
	wire, err := msg.Pack()
	require.NoError(tb, err)
	return wire
}

func tcpPayload(messages ...[]byte) []byte {
	var payload []byte
	for _, msg := range messages {
		payload = binary.BigEndian.AppendUint16(payload, uint16(len(msg)))
		payload = append(payload, msg...)
	}
	return payload
}

func TestUDPQuestionCorrelation(t *testing.T) {
	for name, link := range map[string]testLink{
		"IPv4_OPTIONS_QINQ": {client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP, ipOptions: true, vlan: true},
		"IPv6":              {client: clientIPv6, server: serverIPv6, ipVersion: 6, protocol: protocolUDP},
	} {
		t.Run(name, func(t *testing.T) {
			var flows tracker
			query := dnsMessage(t, 12, "Synthetic.Example.", dnsmessage.TypeA, false, 0)
			wrongName := dnsMessage(t, 12, "other.example.", dnsmessage.TypeA, true, 0)
			wrongType := dnsMessage(t, 12, "synthetic.example.", dnsmessage.TypeAAAA, true, 0)
			response := dnsMessage(t, 12, "synthetic.example.", dnsmessage.TypeA, true, dnsmessage.RCodeNameError)
			flows.observeFrame(link.frame(query, false), 100)
			flows.observeFrame(link.frame(query, false), 120)
			flows.observeFrame(link.frame(wrongName, true), 130)
			flows.observeFrame(link.frame(wrongType, true), 140)
			flows.observeFrame(link.frame(response, false), 160)
			require.Empty(t, flows.snapshot(170))

			flows.observeFrame(link.frame(response, true), 200)
			flows.observeFrame(link.frame(response, true), 220)
			require.Equal(t, []Flow{{
				TimestampUsec: 200,
				LatencyUsec:   100,
				ServerIP:      link.server,
				ClientIP:      link.client,
				Domain:        "synthetic.example",
				ClientPort:    12345,
				QueryType:     uint16(dnsmessage.TypeA),
				RCode:         uint16(dnsmessage.RCodeNameError),
				Protocol:      protocolUDP,
				IPVersion:     link.ipVersion,
			}}, flows.snapshot(220))
		})
	}
}

func TestTCPCompleteFramesAndPartialTail(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query1 := dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, false, 0)
	query2 := dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, false, 0)
	query3 := dnsMessage(t, 3, "partial.example.", dnsmessage.TypeA, false, 0)
	response1 := dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, true, 0)
	response2 := dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, true, 0)
	response3 := dnsMessage(t, 3, "partial.example.", dnsmessage.TypeA, true, 0)

	partial := tcpPayload(query3)
	split := len(partial) - 3
	var flows tracker
	flows.observeFrame(link.frame(append(tcpPayload(query1, query2), partial[:split]...), false), 100)
	flows.observeFrame(link.frame(partial[split:], false), 120)
	flows.observeFrame(link.frame(tcpPayload(response2, response1, response3), true), 150)

	rows := flows.snapshot(150)
	require.Len(t, rows, 2)
	require.Equal(t, "second.example", rows[0].Domain)
	require.Equal(t, "first.example", rows[1].Domain)
	require.Equal(t, uint8(protocolTCP), rows[0].Protocol)
	require.EqualValues(t, 50, rows[1].LatencyUsec)
}

func TestMalformedFramesDoNotCreateQueries(t *testing.T) {
	udp4 := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	udp6 := testLink{client: clientIPv6, server: serverIPv6, ipVersion: 6, protocol: protocolUDP}
	tcp4 := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := dnsMessage(t, 19, "valid.example.", dnsmessage.TypeA, false, 0)
	packet := udp4.frame(query, false)
	response := udp4.frame(dnsMessage(t, 19, "valid.example.", dnsmessage.TypeA, true, 0), true)
	mutate := func(frame []byte, offset int, vals ...byte) []byte {
		frame = slices.Clone(frame)
		copy(frame[offset:], vals)
		return frame
	}
	tests := map[string][]byte{
		"IP header incomplete":    packet[:31],
		"IP payload incomplete":   packet[:len(packet)-1],
		"IP payload padded":       append(mutate(packet, 16, 0, 28), 0, 0),
		"IP bad header length":    mutate(packet, 14, 0x44),
		"IP fragment":             mutate(packet, 20, 0x20),
		"UDP length too small":    mutate(packet, 38, 0, 8),
		"UDP length too large":    mutate(packet, 38, 0xff, 0xff),
		"mDNS port":               mutate(packet, 36, 0x14, 0xe9),
		"IPv6 payload too small":  mutate(udp6.frame(query, false), 18, 0, 8),
		"IPv6 extension header":   mutate(udp6.frame(query, false), 20, 0),
		"TCP header too small":    mutate(tcp4.frame(tcpPayload(query), false), 46, 0x40),
		"TCP length too large":    tcp4.frame(append([]byte{0xff, 0xff}, query...), false),
		"DNS compression loop":    mutate(packet, 54, 0xc0, 12),
		"DNS question count zero": mutate(packet, 46, 0, 0),
	}
	for name, frame := range tests {
		t.Run(name, func(t *testing.T) {
			var flows tracker
			flows.observeFrame(frame, 100)
			flows.observeFrame(response, 110)
			require.Empty(t, flows.snapshot(queryTimeoutUsec+120))
		})
	}
}

func TestRootQuestionHasExplicitDomain(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	query := dnsMessage(t, 12, ".", dnsmessage.TypeNS, false, 0)
	response := dnsMessage(t, 12, ".", dnsmessage.TypeNS, true, 0)
	var flows tracker
	flows.observeFrame(link.frame(query, false), 100)
	flows.observeFrame(link.frame(response, true), 200)
	rows := flows.snapshot(200)
	require.Len(t, rows, 1)
	require.Equal(t, ".", rows[0].Domain)
}

func TestQuestionCorrelationPreservesLiteralLabelBytes(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	tests := map[string]struct {
		query        []byte
		response     []byte
		other        []byte
		display      string
		otherDisplay string
	}{
		"dot versus label separator": {
			query:        []byte{3, 'A', '.', 'b', 0},
			response:     []byte{3, 'a', '.', 'B', 0},
			other:        []byte{1, 'a', 1, 'b', 0},
			display:      "a_b",
			otherDisplay: "a.b",
		},
		"binary and quoted bytes versus underscores": {
			query:        []byte{6, 'A', 0x00, '\\', ' ', 0xff, '1', 0},
			response:     []byte{6, 'a', 0x00, '\\', ' ', 0xff, '1', 0},
			other:        []byte{6, 'a', '_', '_', '_', '_', '1', 0},
			display:      "a____1",
			otherDisplay: "a____1",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			frame := func(qname []byte, response bool) []byte {
				msg := dnsMessage(t, 12, ".", dnsmessage.TypeTXT, response, 0)
				wire := slices.Concat(msg[:12], qname, msg[13:])
				return link.frame(wire, response)
			}
			var flows tracker
			flows.observeFrame(frame(tc.query, false), 100)
			flows.observeFrame(frame(tc.other, false), 120)
			flows.observeFrame(frame(tc.other, true), 180)
			flows.observeFrame(frame(tc.response, true), 200)

			rows := flows.snapshot(200)
			require.Len(t, rows, 2)
			require.Equal(t, tc.otherDisplay, rows[0].Domain)
			require.Equal(t, tc.display, rows[1].Domain)
			require.EqualValues(t, 60, rows[0].LatencyUsec)
			require.EqualValues(t, 100, rows[1].LatencyUsec)
		})
	}
}

func TestQuestionReadsCompressedName(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	query := dnsMessage(t, 12, "synthetic.example.", dnsmessage.TypeA, false, 0)
	responseHeader := dnsMessage(t, 12, ".", dnsmessage.TypeA, true, 0)
	// The synthetic pointer refers to name bytes stored after QTYPE and QCLASS.
	response := slices.Concat(responseHeader[:12], []byte{0xc0, 18}, responseHeader[13:], query[12:len(query)-4])

	var flows tracker
	flows.observeFrame(link.frame(query, false), 100)
	flows.observeFrame(link.frame(response, true), 200)
	rows := flows.snapshot(200)
	require.Len(t, rows, 1)
	require.Equal(t, "synthetic.example", rows[0].Domain)
}

func BenchmarkUDPQuestionCorrelation(b *testing.B) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	for _, domain := range []string{"synthetic.example.", "Synthetic.Example."} {
		b.Run(domain, func(b *testing.B) {
			query := link.frame(dnsMessage(b, 12, domain, dnsmessage.TypeA, false, 0), false)
			response := link.frame(dnsMessage(b, 12, "synthetic.example.", dnsmessage.TypeA, true, 0), true)
			var flows tracker
			now := uint64(100)
			b.ReportAllocs()
			for b.Loop() {
				flows.observeFrame(query, now)
				flows.observeFrame(response, now+1)
				now += 2
			}
		})
	}
}
