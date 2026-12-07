// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	testTCPFIN = 0x01
	testTCPSYN = 0x02
	testTCPRST = 0x04
	testTCPACK = 0x10
)

func TestTCPCompleteFramesAndPartialTail(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query1 := dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, false, 0)
	query2 := dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, false, 0)
	query3 := tcpPayload(dnsMessage(t, 3, "partial.example.", dnsmessage.TypeA, false, 0))
	response1 := dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, true, 0)
	response2 := dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, true, 0)
	response3 := dnsMessage(t, 3, "partial.example.", dnsmessage.TypeA, true, 0)

	// The third query's length prefix spans two packets.
	queries := append(tcpPayload(query1, query2), query3[0])
	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(queries, false, 500, testTCPACK), 100)
	flows.observeFrame(link.frameWithTCPHeader(query3[1:], false, 500+uint32(len(queries)), testTCPACK), 120)
	flows.observeFrame(link.frameWithTCPHeader(tcpPayload(response2, response1, response3), true, 900, testTCPACK), 150)

	require.Equal(t, []Flow{
		link.tcpFlow("second.example", dnsmessage.TypeAAAA, 150, 50),
		link.tcpFlow("first.example", dnsmessage.TypeA, 150, 50),
		link.tcpFlow("partial.example", dnsmessage.TypeA, 150, 30),
	}, flows.snapshot(150))
}

func TestTCPThreeSegmentReplyAndSameConnectionFollowUp(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "large.example.", dnsmessage.TypeTXT, false, 0))
	largeReply := tcpPayload(largeTCPTestReply(t))
	require.Len(t, largeReply, 3437)
	smallQuery := tcpPayload(dnsMessage(t, 2, "small.example.", dnsmessage.TypeA, false, 0))
	smallReply := tcpPayload(dnsMessage(t, 2, "small.example.", dnsmessage.TypeA, true, 0))

	const firstEnd, secondEnd = 1448, 2 * 1448
	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK), 100)
	flows.observeFrame(link.frameWithTCPHeader(largeReply[:firstEnd], true, 900, testTCPACK), 130)
	require.Empty(t, flows.snapshot(130))
	flows.observeFrame(link.frameWithTCPHeader(largeReply[firstEnd:secondEnd], true, 900+firstEnd, testTCPACK), 150)
	require.Empty(t, flows.snapshot(150))
	flows.observeFrame(link.frameWithTCPHeader(largeReply[secondEnd:], true, 900+secondEnd, testTCPACK), 180)

	wantLarge := link.tcpFlow("large.example", dnsmessage.TypeTXT, 180, 80)
	require.Equal(t, []Flow{wantLarge}, flows.snapshot(180))
	flows.observeFrame(link.frameWithTCPHeader(smallQuery, false, 500+uint32(len(query)), testTCPACK), 200)
	flows.observeFrame(link.frameWithTCPHeader(smallReply, true, 900+uint32(len(largeReply)), testTCPACK), 230)
	require.Equal(t, []Flow{wantLarge, link.tcpFlow("small.example", dnsmessage.TypeA, 230, 30)}, flows.snapshot(230))
}

func TestTCPRetransmittedAndOverlappingBytesAcrossSequenceWrap(t *testing.T) {
	link := testLink{client: clientIPv6, server: serverIPv6, ipVersion: 6, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "wrapped.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 1, "wrapped.example.", dnsmessage.TypeA, true, 0))
	replyStart := uint32(math.MaxUint32 - 7)

	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK), 100)
	flows.observeFrame(link.frameWithTCPHeader(reply[:13], true, replyStart, testTCPACK), 120)
	flows.observeFrame(link.frameWithTCPHeader(reply[:13], true, replyStart, testTCPACK), 125)
	require.Empty(t, flows.snapshot(125))
	flows.observeFrame(link.frameWithTCPHeader(reply[6:], true, replyStart+6, testTCPACK), 140)

	want := link.tcpFlow("wrapped.example", dnsmessage.TypeA, 140, 40)
	require.Equal(t, []Flow{want}, flows.snapshot(140))

	// A new request may reuse the DNS ID. Replayed TCP bytes cannot answer it.
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500+uint32(len(query)), testTCPACK), 150)
	flows.observeFrame(link.frameWithTCPHeader(reply, true, replyStart, testTCPACK), 160)
	require.Equal(t, []Flow{want}, flows.snapshot(160))
	flows.observeFrame(link.frameWithTCPHeader(reply, true, replyStart+uint32(len(reply)), testTCPACK), 180)
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK), 190)
	require.Equal(t, []Flow{want, link.tcpFlow("wrapped.example", dnsmessage.TypeA, 180, 30)},
		flows.snapshot(190+queryTimeoutUsec))
}

func TestTCPOutOfOrderReplyWithSequenceGap(t *testing.T) {
	for name, tc := range map[string]struct {
		fillGap      bool
		anchorViaSYN bool
	}{
		"gap fills":                 {fillGap: true},
		"gap persists":              {},
		"gap immediately after SYN": {fillGap: true, anchorViaSYN: true},
	} {
		t.Run(name, func(t *testing.T) {
			link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
			query1 := dnsMessage(t, 1, "gap.example.", dnsmessage.TypeA, false, 0)
			query2 := dnsMessage(t, 2, "later.example.", dnsmessage.TypeA, false, 0)
			reply1 := tcpPayload(dnsMessage(t, 1, "gap.example.", dnsmessage.TypeA, true, 0))
			reply2 := tcpPayload(dnsMessage(t, 2, "later.example.", dnsmessage.TypeA, true, 0))

			var flows tracker
			inOrder := 8
			if tc.anchorViaSYN {
				flows.observeFrame(link.frameWithTCPHeader(nil, false, 499, testTCPSYN), 50)
				flows.observeFrame(link.tcpSYNACK(899, 500), 70)
				inOrder = 0
			}
			flows.observeFrame(link.frameWithTCPHeader(tcpPayload(query1, query2), false, 500, testTCPACK), 100)
			if inOrder > 0 {
				flows.observeFrame(link.frameWithTCPHeader(reply1[:inOrder], true, 900, testTCPACK), 120)
			}
			flows.observeFrame(link.frameWithTCPHeader(reply2, true, 900+uint32(len(reply1)), testTCPACK), 140)
			require.Empty(t, flows.snapshot(140))

			if tc.fillGap {
				flows.observeFrame(link.frameWithTCPHeader(reply1[inOrder:], true, 900+uint32(inOrder), testTCPACK), 160)
				require.Equal(t, []Flow{
					link.tcpFlow("gap.example", dnsmessage.TypeA, 160, 60),
					link.tcpFlow("later.example", dnsmessage.TypeA, 160, 60),
				}, flows.snapshot(160))
				return
			}

			wantGap := link.tcpFlow("gap.example", dnsmessage.TypeA, 100+queryTimeoutUsec, 0)
			wantLater := link.tcpFlow("later.example", dnsmessage.TypeA, 100+queryTimeoutUsec, 0)
			wantGap.TimedOut = true
			wantLater.TimedOut = true
			require.ElementsMatch(t, []Flow{wantGap, wantLater}, flows.snapshot(100+queryTimeoutUsec))
		})
	}
}

func TestTCPConnectionHalfCloseAndTupleReuse(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "closed.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 1, "closed.example.", dnsmessage.TypeA, true, 0))
	freshQuery := tcpPayload(dnsMessage(t, 2, "reused.example.", dnsmessage.TypeA, false, 0))
	freshReply := tcpPayload(dnsMessage(t, 2, "reused.example.", dnsmessage.TypeA, true, 0))

	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(nil, false, 499, testTCPSYN), 50)
	flows.observeFrame(link.tcpSYNACK(899, 500), 70)
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK|testTCPFIN), 100)
	flows.observeFrame(link.frameWithTCPHeader(reply[:1], true, 900, testTCPACK), 120)
	require.Empty(t, flows.snapshot(120))
	flows.observeFrame(link.frameWithTCPHeader(reply[1:], true, 901, testTCPACK|testTCPFIN), 140)
	closed := link.tcpFlow("closed.example", dnsmessage.TypeA, 140, 40)
	require.Equal(t, []Flow{closed}, flows.snapshot(140))

	flows.observeFrame(link.frameWithTCPHeader(nil, false, 199, testTCPSYN), 150)
	flows.observeFrame(link.tcpSYNACK(399, 200), 160)
	flows.observeFrame(link.frameWithTCPHeader(freshQuery, false, 200, testTCPACK), 200)
	flows.observeFrame(link.frameWithTCPHeader(freshReply, true, 400, testTCPACK), 230)
	require.Equal(t, []Flow{closed, link.tcpFlow("reused.example", dnsmessage.TypeA, 230, 30)}, flows.snapshot(230))
}

func TestTCPConnectionReuseWithoutClientSYN(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	oldQuery := tcpPayload(dnsMessage(t, 1, "old.example.", dnsmessage.TypeA, false, 0))
	oldReply := tcpPayload(dnsMessage(t, 1, "old.example.", dnsmessage.TypeA, true, 0))
	query := tcpPayload(dnsMessage(t, 2, "reused.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 2, "reused.example.", dnsmessage.TypeA, true, 0))

	for _, previousClosed := range []bool{true, false} {
		name := "partial directions"
		if previousClosed {
			name = "closed directions"
		}
		t.Run(name, func(t *testing.T) {
			var flows tracker
			flows.observeFrame(link.frameWithTCPHeader(nil, false, 499, testTCPSYN), 50)
			flows.observeFrame(link.tcpSYNACK(899, 500), 70)
			var want []Flow
			if previousClosed {
				flows.observeFrame(link.frameWithTCPHeader(oldQuery, false, 500, testTCPACK|testTCPFIN), 100)
				flows.observeFrame(link.frameWithTCPHeader(oldReply, true, 900, testTCPACK|testTCPFIN), 120)
				want = append(want, link.tcpFlow("old.example", dnsmessage.TypeA, 120, 20))
			} else {
				flows.observeFrame(link.frameWithTCPHeader(oldQuery[:8], false, 500, testTCPACK), 100)
				flows.observeFrame(link.frameWithTCPHeader(oldReply[:8], true, 900, testTCPACK), 120)
			}

			// Capture resumes at the new connection's SYN-ACK.
			flows.observeFrame(link.tcpSYNACK(399, 200), 160)
			flows.observeFrame(link.frameWithTCPHeader(query[:8], false, 200, testTCPACK), 200)
			flows.observeFrame(link.frameWithTCPHeader(query[8:], false, 208, testTCPACK), 210)
			flows.observeFrame(link.frameWithTCPHeader(reply, true, 400, testTCPACK), 230)
			want = append(want, link.tcpFlow("reused.example", dnsmessage.TypeA, 230, 20))
			require.Equal(t, want, flows.snapshot(230))
		})
	}
}

func TestTCPPendingQuestionsAreIsolatedAcrossReconnect(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "reused.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 1, "reused.example.", dnsmessage.TypeA, true, 0))

	const firstQueryAt, secondQueryAt, replyAt = 100_000, 1_100_000, 1_200_000
	const firstDeadline, secondDeadline = firstQueryAt + queryTimeoutUsec, secondQueryAt + queryTimeoutUsec
	for _, tc := range []struct {
		name         string
		observeSYN   bool
		observeQuery bool
	}{
		{name: "opening SYN captured", observeSYN: true, observeQuery: true},
		{name: "opening SYN missed", observeQuery: true},
		{name: "opening SYN and new question missed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var flows tracker
			flows.observeFrame(link.frameWithTCPHeader(nil, false, 499, testTCPSYN), 50_000)
			flows.observeFrame(link.tcpSYNACK(899, 500), 70_000)
			flows.observeFrame(link.frameWithTCPHeaderAndAck(query, false, 500, testTCPACK, 900), firstQueryAt)

			// Capture misses the old connection's close.
			if tc.observeSYN {
				flows.observeFrame(link.frameWithTCPHeader(nil, false, 199, testTCPSYN), 1_000_000)
			}
			flows.observeFrame(link.tcpSYNACK(399, 200), 1_020_000)
			if tc.observeQuery {
				flows.observeFrame(link.frameWithTCPHeaderAndAck(query, false, 200, testTCPACK, 400), secondQueryAt)
			}
			flows.observeFrame(link.frameWithTCPHeaderAndAck(reply, true, 400, testTCPACK, 200+uint32(len(query))), replyAt)

			var want []Flow
			if tc.observeQuery {
				want = append(want, link.tcpFlow("reused.example", dnsmessage.TypeA, replyAt, 100_000))
			}
			require.Equal(t, want, flows.snapshot(replyAt))
			require.Equal(t, want, flows.snapshot(firstDeadline-1))

			timedOut := link.tcpFlow("reused.example", dnsmessage.TypeA, firstDeadline, 0)
			timedOut.TimedOut = true
			want = append(want, timedOut)
			require.Equal(t, want, flows.snapshot(firstDeadline))
			require.Equal(t, want, flows.snapshot(secondDeadline))
		})
	}
}

func TestTCPSYNACKPreservesAcknowledgedClientSYNData(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "early.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 1, "early.example.", dnsmessage.TypeA, true, 0))

	const clientSYN, serverSYN = 499, 899
	const split = 8
	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(query[:split], false, clientSYN, testTCPSYN), 50)
	flows.observeFrame(link.tcpSYNACK(serverSYN, clientSYN+1+split), 70)
	flows.observeFrame(link.frameWithTCPHeader(query[split:], false, clientSYN+1+split, testTCPACK), 100)
	flows.observeFrame(link.frameWithTCPHeader(reply, true, serverSYN+1, testTCPACK), 130)
	require.Equal(t, []Flow{link.tcpFlow("early.example", dnsmessage.TypeA, 130, 30)}, flows.snapshot(130))
}

func TestTCPRepeatedSYNACKPreservesClientProgress(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "retransmit.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 1, "retransmit.example.", dnsmessage.TypeA, true, 0))

	var flows tracker
	synACK := link.tcpSYNACK(899, 500)
	flows.observeFrame(synACK, 70)
	flows.observeFrame(link.frameWithTCPHeader(query[:8], false, 500, testTCPACK), 100)
	flows.observeFrame(synACK, 110)
	flows.observeFrame(link.frameWithTCPHeader(query[8:], false, 508, testTCPACK), 120)
	flows.observeFrame(synACK, 125)
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500+uint32(len(query)), testTCPACK), 130)
	flows.observeFrame(link.frameWithTCPHeader(reply, true, 900, testTCPACK), 150)
	require.Equal(t, []Flow{link.tcpFlow("retransmit.example", dnsmessage.TypeA, 150, 30)}, flows.snapshot(150))
}

func TestTCPResetDiscardsPartialReply(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	query := tcpPayload(dnsMessage(t, 1, "reset.example.", dnsmessage.TypeA, false, 0))
	reply := tcpPayload(dnsMessage(t, 1, "reset.example.", dnsmessage.TypeA, true, 0))

	var flows tracker
	flows.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK), 100)
	flows.observeFrame(link.frameWithTCPHeader(reply[:2], true, 900, testTCPACK), 120)
	flows.observeFrame(link.frameWithTCPHeaderAndAck(nil, false, 500+uint32(len(query)), testTCPACK|testTCPRST, 902), 140)
	// The trailing bytes can still be in flight when the opposite direction resets the connection.
	flows.observeFrame(link.frameWithTCPHeader(reply[2:], true, 902, testTCPACK), 160)
	require.Empty(t, flows.snapshot(160))
	reset := link.tcpFlow("reset.example", dnsmessage.TypeA, 100+queryTimeoutUsec, 0)
	reset.TimedOut = true
	require.Equal(t, []Flow{reset}, flows.snapshot(100+queryTimeoutUsec))
}

func largeTCPTestReply(t *testing.T) []byte {
	t.Helper()
	name := dnsmessage.MustNewName("large.example.")
	txt := make([]string, 14)
	for i := range txt[:13] {
		txt[i] = strings.Repeat("x", 255)
	}
	// The last TXT string brings the TCP-framed message to 3437 bytes.
	txt[13] = strings.Repeat("x", 63)
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 1, Response: true},
		Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeTXT, Class: dnsmessage.ClassINET}},
		Answers: []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: name, Class: dnsmessage.ClassINET},
			Body:   &dnsmessage.TXTResource{TXT: txt},
		}},
	}
	wire, err := msg.Pack()
	require.NoError(t, err)
	return wire
}

func (l testLink) tcpFlow(domain string, qtype dnsmessage.Type, completed, latency uint64) Flow {
	return Flow{
		TimestampUsec: completed,
		LatencyUsec:   latency,
		ServerIP:      l.server,
		ClientIP:      l.client,
		Domain:        domain,
		ClientPort:    12345,
		QueryType:     uint16(qtype),
		Protocol:      protocolTCP,
		IPVersion:     l.ipVersion,
	}
}
