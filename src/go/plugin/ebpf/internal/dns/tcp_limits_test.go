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
}
