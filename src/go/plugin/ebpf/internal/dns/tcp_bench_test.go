// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"testing"

	"golang.org/x/net/dns/dnsmessage"
)

// Measure complete messages on a persistent connection, including DNS correlation.
func BenchmarkTCPQuestionCorrelation(b *testing.B) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	q := tcpPayload(dnsMessage(b, 23, "synthetic.example.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(b, 23, "synthetic.example.", dnsmessage.TypeA, true, 0))
	query, reply := link.frame(q, false), link.frame(r, true)
	const seqOffset = ethernetHeaderSize + ipv4HeaderSize + 4
	var flows tracker
	var sent, received uint32
	now := uint64(100)
	b.ReportAllocs()
	for b.Loop() {
		binary.BigEndian.PutUint32(query[seqOffset:], sent)
		binary.BigEndian.PutUint32(reply[seqOffset:], received)
		flows.observeFrame(query, now)
		flows.observeFrame(reply, now+1)
		sent += uint32(len(q))
		received += uint32(len(r))
		now += 2
	}
}
