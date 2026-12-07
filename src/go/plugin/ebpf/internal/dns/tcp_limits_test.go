// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func tcpTestPeer(i int) testLink {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	binary.BigEndian.PutUint16(link.client[2:4], uint16(i))
	return link
}

func TestTCPBufferBudgetPreservesNextFrame(t *testing.T) {
	var flows tracker
	const size = 1 << 15
	for i := range tcpBufferBudget / size {
		flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader([]byte{0x80, 0x00}, true, 100, testTCPACK), 1)
	}
	require.Equal(t, tcpBufferBudget, flows.tcp.buffered)

	// A partial message exceeds the budget. Its remaining bytes can still be
	// skipped exactly, even when the next valid reply follows in the same segment.
	link := tcpTestPeer(1000)
	query := tcpPayload(dnsMessage(t, 12, "after-budget.test.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 12, "after-budget.test.", dnsmessage.TypeA, true, 0))
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK), 2)
	flows.observeFrame(link.frameWithTCPHeader([]byte{0, 40, 0}, true, 100, testTCPACK), 3)
	remaining := append(make([]byte, 39), reply...)
	flows.observeFrame(link.frameWithTCPHeader(remaining, true, 103, testTCPACK), 4)
	require.Equal(t, []Flow{link.tcpFlow("after-budget.test", dnsmessage.TypeA, 4, 2)}, flows.snapshot(4))
	require.Equal(t, tcpBufferBudget, flows.tcp.buffered)

	flows.snapshot(4 + queryTimeoutUsec)
	require.Zero(t, flows.tcp.buffered)
	require.Empty(t, flows.tcp.byDirection)
}

func TestTCPReorderWindowAndQueueLimit(t *testing.T) {
	link := tcpTestPeer(1)
	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(nil, true, 99, testTCPSYN|testTCPACK), 1)
	flows.observeFrame(link.frameWithTCPHeader([]byte{1}, true, 100+tcpWindowBytes, testTCPACK), 2)
	require.Zero(t, flows.tcp.buffered)

	for i := range tcpSegmentLimit + 1 {
		seq := uint32(101 + 2*i)
		flows.observeFrame(link.frameWithTCPHeader([]byte{1}, true, seq, testTCPACK), 3)
		flows.observeFrame(link.frameWithTCPHeader([]byte{1}, true, seq, testTCPACK), 3)
	}
	require.Equal(t, tcpSegmentLimit, flows.tcp.buffered)
	// Later packets beyond the gap do not extend the lifetime of the hole.
	flows.snapshot(1 + queryTimeoutUsec)
	require.Zero(t, flows.tcp.buffered)
	require.Empty(t, flows.tcp.byDirection)
}

func TestTCPDirectionLimitPreservesCompleteMessages(t *testing.T) {
	var flows tracker
	for i := range tcpDirectionLimit {
		flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
	}
	link := tcpTestPeer(tcpDirectionLimit)
	q := tcpPayload(dnsMessage(t, 4, "aligned.test.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 4, "aligned.test.", dnsmessage.TypeA, true, 0))
	flows.observeFrame(link.frameWithTCPHeader(q, false, 100, testTCPACK), 2)
	flows.observeFrame(link.frameWithTCPHeader(r, true, 400, testTCPACK), 3)
	require.Len(t, flows.tcp.byDirection, tcpDirectionLimit)
	require.Equal(t, []Flow{link.tcpFlow("aligned.test", dnsmessage.TypeA, 3, 1)}, flows.snapshot(3))

	// This tuple has no direction slot. Its unanswered request must still
	// time out independently of a successful retry on a new connection.
	flows.observeFrame(link.frameWithTCPHeader(q, false, 500, testTCPACK), 10)
	flows.observeFrame(link.tcpSYNACK(799, 600), 20)
	flows.observeFrame(link.frameWithTCPHeader(q, false, 600, testTCPACK), 30)
	flows.observeFrame(link.frameWithTCPHeader(r, true, 800, testTCPACK), 35)
	timedOut := link.tcpFlow("aligned.test", dnsmessage.TypeA, 10+queryTimeoutUsec, 0)
	timedOut.TimedOut = true
	require.Equal(t, []Flow{
		link.tcpFlow("aligned.test", dnsmessage.TypeA, 3, 1),
		link.tcpFlow("aligned.test", dnsmessage.TypeA, 35, 5),
		timedOut,
	}, flows.snapshot(10+queryTimeoutUsec))
	flows.snapshot(35 + queryTimeoutUsec)
	require.Empty(t, flows.tcp.connections)
}

func TestTCPAlignedQueryKeepsItsHandshakeAtDirectionLimit(t *testing.T) {
	var flows tracker
	for i := range tcpDirectionLimit {
		flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
	}
	link := tcpTestPeer(tcpDirectionLimit)
	q := tcpPayload(dnsMessage(t, 4, "aligned.test.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 4, "aligned.test.", dnsmessage.TypeA, true, 0))

	// A SYN can carry more than one query. The server acknowledges the whole segment.
	q2 := tcpPayload(dnsMessage(t, 5, "early.test.", dnsmessage.TypeA, false, 0))
	r2 := tcpPayload(dnsMessage(t, 5, "early.test.", dnsmessage.TypeA, true, 0))
	early := append(append([]byte{}, q...), q2...)
	flows.observeFrame(link.frameWithTCPHeader(early, false, 99, testTCPSYN), 10)
	ack := link.tcpSYNACK(399, 100+uint32(len(early)))
	flows.observeFrame(ack, 12)
	flows.observeFrame(ack, 13)
	flows.observeFrame(link.frameWithTCPHeader(append(r, r2...), true, 400, testTCPACK), 20)

	// A repeated SYN-ACK after the first ordinary query belongs to the same handshake.
	flows.observeFrame(link.frameWithTCPHeader(nil, false, 599, testTCPSYN), 30)
	ack = link.tcpSYNACK(899, 600)
	flows.observeFrame(ack, 31)
	flows.observeFrame(link.frameWithTCPHeaderAndAck(q, false, 600, testTCPACK, 900), 35)
	flows.observeFrame(ack, 36)
	flows.observeFrame(link.frameWithTCPHeader(r, true, 900, testTCPACK), 40)
	// The first answer released its pending question. A subsequent exchange
	// on the same connection must still recognize its opening handshake.
	flows.observeFrame(link.frameWithTCPHeaderAndAck(q2, false, 600+uint32(len(q)), testTCPACK, 900+uint32(len(r))), 45)
	flows.observeFrame(ack, 46)
	flows.observeFrame(link.frameWithTCPHeader(r2, true, 900+uint32(len(r)), testTCPACK), 52)
	require.Equal(t, []Flow{
		link.tcpFlow("aligned.test", dnsmessage.TypeA, 20, 10),
		link.tcpFlow("early.test", dnsmessage.TypeA, 20, 10),
		link.tcpFlow("aligned.test", dnsmessage.TypeA, 40, 5),
		link.tcpFlow("early.test", dnsmessage.TypeA, 52, 7),
	}, flows.snapshot(52+queryTimeoutUsec))
	require.Empty(t, flows.tcp.connections)
}

func TestTCPAlignedReconnectAfterCompletedQuery(t *testing.T) {
	link := tcpTestPeer(tcpDirectionLimit)
	q := tcpPayload(dnsMessage(t, 7, "reuse.test.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 7, "reuse.test.", dnsmessage.TypeA, true, 0))
	for _, tc := range []struct {
		name  string
		admit bool
		reset bool
	}{
		{name: "aligned reply"},
		{name: "aligned reset", reset: true},
		{name: "admitted reply", admit: true},
		{name: "admitted reset", admit: true, reset: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var flows tracker
			for i := range tcpDirectionLimit {
				flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
			}
			flows.observeFrame(link.frameWithTCPHeaderAndAck(q, false, 5000, testTCPACK, 9000), 10)
			flows.observeFrame(link.frameWithTCPHeaderAndAck(r, true, 9000, testTCPACK, 5000+uint32(len(q))), 20)
			if tc.admit {
				flows.observeFrame(tcpTestPeer(0).frameWithTCPHeader(nil, false, 100, testTCPRST), 25)
			}

			// Capture resumes at the first query of the new connection. Its
			// retransmitted SYN-ACK confirms the opening after that query.
			flows.observeFrame(link.frameWithTCPHeaderAndAck(q, false, 500, testTCPACK, 900), 30)
			flows.observeFrame(link.tcpSYNACK(899, 500), 32)
			if tc.reset {
				flows.observeFrame(link.frameWithTCPHeaderAndAck(nil, true, 900, testTCPRST|testTCPACK, 500+uint32(len(q))), 35)
			}
			flows.observeFrame(link.frameWithTCPHeaderAndAck(r, true, 900, testTCPACK, 500+uint32(len(q))), 40)
			want := link.tcpFlow("reuse.test", dnsmessage.TypeA, 40, 10)
			if tc.reset {
				want = link.tcpFlow("reuse.test", dnsmessage.TypeA, 30+queryTimeoutUsec, 0)
				want.TimedOut = true
			}
			require.Equal(t, []Flow{link.tcpFlow("reuse.test", dnsmessage.TypeA, 20, 10), want}, flows.snapshot(40+queryTimeoutUsec))
		})
	}
}

func TestTCPRecentAlignedHandshakesStayBounded(t *testing.T) {
	var flows tracker
	for i := range tcpDirectionLimit {
		flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
	}
	q := tcpPayload(dnsMessage(t, 7, "recent.test.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 7, "recent.test.", dnsmessage.TypeA, true, 0))
	var now uint64 = 10
	for i := range pendingLimit {
		link := tcpTestPeer(tcpDirectionLimit + i)
		flows.observeFrame(link.frameWithTCPHeaderAndAck(q, false, 100, testTCPACK, 400), now)
		flows.observeFrame(link.frameWithTCPHeaderAndAck(r, true, 400, testTCPACK, 100+uint32(len(q))), now+1)
		now += 2
	}
	require.Equal(t, pendingLimit, flows.tcp.recentAligned.Len())

	// An unanswered question on the oldest connection retains its own reference
	// when another completed exchange displaces the remembered handshake.
	first := tcpTestPeer(tcpDirectionLimit)
	request := first.frameWithTCPHeaderAndAck(q, false, 100+uint32(len(q)), testTCPACK, 400+uint32(len(r)))
	flows.observeFrame(request, now)
	extra := tcpTestPeer(tcpDirectionLimit + pendingLimit)
	flows.observeFrame(extra.frameWithTCPHeaderAndAck(q, false, 100, testTCPACK, 400), now+1)
	flows.observeFrame(extra.frameWithTCPHeader(r, true, 400, testTCPACK), now+2)
	require.Equal(t, pendingLimit, flows.tcp.recentAligned.Len())
	require.Len(t, flows.tcp.connections, tcpDirectionLimit+pendingLimit+1)
	flows.observeFrame(first.frameWithTCPHeader(r, true, 400+uint32(len(r)), testTCPACK), now+3)
	rows := flows.snapshot(now + 3)
	require.Len(t, rows, pendingLimit+2)
	require.Equal(t, first.tcpFlow("recent.test", dnsmessage.TypeA, now+3, 3), rows[len(rows)-1])
	require.Len(t, flows.tcp.connections, tcpDirectionLimit+pendingLimit)

	// Only the last matched reply remains within the retention window.
	flows.snapshot(now + 2 + queryTimeoutUsec)
	require.Len(t, flows.tcp.connections, 1)
	flows.snapshot(now + 3 + queryTimeoutUsec)
	require.Empty(t, flows.tcp.connections)
	require.Zero(t, flows.tcp.recentAligned.Len())
}

func TestTCPAlignedHandshakeSurvivesStreamAdmission(t *testing.T) {
	var flows tracker
	for i := range tcpDirectionLimit {
		flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
	}
	link := tcpTestPeer(tcpDirectionLimit)
	earlyLink := tcpTestPeer(tcpDirectionLimit + 1)
	q1 := tcpPayload(dnsMessage(t, 1, "first.test.", dnsmessage.TypeA, false, 0))
	r1 := tcpPayload(dnsMessage(t, 1, "first.test.", dnsmessage.TypeA, true, 0))
	q2 := tcpPayload(dnsMessage(t, 2, "second.test.", dnsmessage.TypeA, false, 0))
	r2 := tcpPayload(dnsMessage(t, 2, "second.test.", dnsmessage.TypeA, true, 0))
	synAck := link.tcpSYNACK(899, 600)
	flows.observeFrame(synAck, 10)
	flows.observeFrame(link.frameWithTCPHeaderAndAck(q1, false, 600, testTCPACK, 900), 15)
	early := earlyLink.frameWithTCPHeader(q1, false, 99, testTCPSYN)
	flows.observeFrame(early, 18)

	// The next query and its reply acquire direction slots on this connection.
	for i := range 2 {
		flows.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 100, testTCPRST), 20)
	}
	flows.observeFrame(link.frameWithTCPHeaderAndAck(q2, false, 600+uint32(len(q1)), testTCPACK, 900), 25)
	flows.observeFrame(link.frameWithTCPHeader(r2, true, 900, testTCPACK), 30)
	flows.observeFrame(synAck, 32)
	flows.observeFrame(link.frameWithTCPHeader(r1, true, 900+uint32(len(r2)), testTCPACK), 40)

	// The server gets a slot before an opening SYN carrying data is repeated.
	flows.observeFrame(tcpTestPeer(2).frameWithTCPHeader(nil, false, 100, testTCPRST), 41)
	flows.observeFrame(earlyLink.tcpSYNACK(499, 100+uint32(len(q1))), 42)
	flows.observeFrame(early, 44)
	flows.observeFrame(earlyLink.frameWithTCPHeader(r1, true, 500, testTCPACK), 48)
	require.Equal(t, []Flow{
		link.tcpFlow("second.test", dnsmessage.TypeA, 30, 5),
		link.tcpFlow("first.test", dnsmessage.TypeA, 40, 25),
		earlyLink.tcpFlow("first.test", dnsmessage.TypeA, 48, 30),
	}, flows.snapshot(48+queryTimeoutUsec))
}

// Closed connections still reject retransmits, but must not exclude new
// segmented replies during a burst of short-lived TCP connections.
func TestTCPAdmissionAfterGracefulCloses(t *testing.T) {
	var flows tracker
	for i := range tcpDirectionLimit / 2 {
		link := tcpTestPeer(i)
		flows.observeFrame(link.frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
		flows.observeFrame(link.frameWithTCPHeader(nil, true, 199, testTCPSYN|testTCPACK), 1)
		flows.observeFrame(link.frameWithTCPHeader(nil, false, 100, testTCPFIN|testTCPACK), 1)
		flows.observeFrame(link.frameWithTCPHeader(nil, true, 200, testTCPFIN|testTCPACK), 1)
	}
	link := tcpTestPeer(tcpDirectionLimit)
	q := tcpPayload(dnsMessage(t, 3, "new.test.", dnsmessage.TypeTXT, false, 0))
	r := tcpPayload(dnsMessage(t, 3, "new.test.", dnsmessage.TypeTXT, true, 0))
	flows.observeFrame(link.frameWithTCPHeader(q, false, 400, testTCPACK), 2)
	flows.observeFrame(link.frameWithTCPHeader(r[:1], true, 800, testTCPACK), 3)
	flows.observeFrame(link.frameWithTCPHeader(r[1:], true, 801, testTCPACK), 4)
	require.Equal(t, []Flow{link.tcpFlow("new.test", dnsmessage.TypeTXT, 4, 2)}, flows.snapshot(4))
}

func TestTCPClosedDirectionsIgnoreRetransmissions(t *testing.T) {
	link := tcpTestPeer(1)
	q := tcpPayload(dnsMessage(t, 3, "done.test.", dnsmessage.TypeTXT, false, 0))
	r := tcpPayload(dnsMessage(t, 3, "done.test.", dnsmessage.TypeTXT, true, 0))
	query := link.frameWithTCPHeader(q, false, 400, testTCPACK|testTCPFIN)
	var flows tracker
	flows.observeFrame(query, 1)
	flows.observeFrame(link.frameWithTCPHeader(r, true, 800, testTCPACK|testTCPFIN), 2)
	flows.observeFrame(query, 3)
	require.Equal(t, []Flow{link.tcpFlow("done.test", dnsmessage.TypeTXT, 2, 1)}, flows.snapshot(3+queryTimeoutUsec))
	require.Empty(t, flows.tcp.byDirection)
	require.Empty(t, flows.pending)
}
