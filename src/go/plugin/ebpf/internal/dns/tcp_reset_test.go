// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func TestTCPResetAtOpeningAndHalfClose(t *testing.T) {
	link := tcpTestPeer(1)
	q := tcpPayload(dnsMessage(t, 7, "closing.example.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 7, "closing.example.", dnsmessage.TypeA, true, 0))
	t.Run("opening refused", func(t *testing.T) {
		var tr tracker
		tr.observeFrame(link.frameWithTCPHeader(nil, false, 499, testTCPSYN), 1)
		tr.observeFrame(link.frameWithTCPHeaderAndAck(nil, true, 0, testTCPRST|testTCPACK, 500), 2)
		require.Empty(t, tr.tcp.byDirection)
		require.Empty(t, tr.tcp.connections)
	})
	t.Run("FIN advances through wrap", func(t *testing.T) {
		var tr tracker
		seq := -uint32(len(q) + 1)
		tr.observeFrame(link.frameWithTCPHeaderAndAck(q, false, seq, testTCPFIN|testTCPACK, 900), 1)
		tr.observeFrame(link.frameWithTCPHeader(nil, false, 0, testTCPRST), 2)
		tr.observeFrame(link.frameWithTCPHeaderAndAck(r, true, 900, testTCPACK, 0), 3)
		timeout := link.tcpFlow("closing.example", dnsmessage.TypeA, 1+queryTimeoutUsec, 0)
		timeout.TimedOut = true
		require.Equal(t, []Flow{timeout}, tr.snapshot(1+queryTimeoutUsec))
	})
}

func TestTCPResetBelongsToCurrentDNSConnection(t *testing.T) {
	link := tcpTestPeer(tcpDirectionLimit)
	name := "retry.example"
	q := tcpPayload(dnsMessage(t, 7, name+".", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 7, name+".", dnsmessage.TypeA, true, 0))
	const oldAt, retryAt, replyAt = 100_000, 1_100_000, 1_200_000
	const oldDeadline, retryDeadline = oldAt + queryTimeoutUsec, retryAt + queryTimeoutUsec
	for _, admission := range []string{"tracked", "packet aligned"} {
		t.Run(admission, func(t *testing.T) {
			for _, tc := range []struct {
				name                        string
				current, sameServerSequence bool
			}{
				{name: "previous connection"},
				{name: "previous connection with matching server sequence", sameServerSequence: true},
				{name: "current connection", current: true},
			} {
				t.Run(tc.name, func(t *testing.T) {
					var tr tracker
					if admission == "packet aligned" {
						for i := range tcpDirectionLimit {
							tr.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
						}
					}
					// Both incarnations use the same addresses, ports, question and ID.
					// Keep the reset returned for each exchange so its origin is explicit.
					start := func(client, server uint32, at uint64) []byte {
						tr.observeFrame(link.frameWithTCPHeader(nil, false, client-1, testTCPSYN), at-2)
						tr.observeFrame(link.tcpSYNACK(server-1, client), at-1)
						tr.observeFrame(link.frameWithTCPHeaderAndAck(q, false, client, testTCPACK, server), at)
						return link.frameWithTCPHeaderAndAck(nil, true, server, testTCPRST|testTCPACK, client+uint32(len(q)))
					}
					oldReset := start(500, 900, oldAt)
					const client = 2000
					server := uint32(4000)
					if tc.sameServerSequence {
						server = 900
					}
					newReset := start(client, server, retryAt)
					require.Len(t, tr.pending, 2)
					reset := oldReset
					if tc.current {
						reset = newReset
					}
					tr.observeFrame(reset, retryAt+1)
					tr.observeFrame(link.frameWithTCPHeaderAndAck(r, true, server, testTCPACK, client+uint32(len(q))), replyAt)
					var want []Flow
					if !tc.current {
						want = append(want, link.tcpFlow(name, dnsmessage.TypeA, replyAt, replyAt-retryAt))
					}
					require.Equal(t, want, tr.snapshot(replyAt))
					require.Equal(t, want, tr.snapshot(oldDeadline-1))
					expired := link.tcpFlow(name, dnsmessage.TypeA, oldDeadline, 0)
					expired.TimedOut = true
					want = append(want, expired)
					require.Equal(t, want, tr.snapshot(oldDeadline))
					if tc.current {
						expired.TimestampUsec = retryDeadline
						want = append(want, expired)
					}
					require.Equal(t, want, tr.snapshot(retryDeadline))
					require.Equal(t, want, tr.snapshot(retryDeadline+1_000_000))
					require.Empty(t, tr.pending)
				})
			}
		})
	}
}

func TestTCPResetSurvivesStreamAdmissionOnRetransmission(t *testing.T) {
	var tr tracker
	for i := range tcpDirectionLimit {
		tr.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
	}
	link := tcpTestPeer(tcpDirectionLimit)
	q := tcpPayload(dnsMessage(t, 3, "admitted.example.", dnsmessage.TypeA, false, 0))
	r := tcpPayload(dnsMessage(t, 3, "admitted.example.", dnsmessage.TypeA, true, 0))
	tr.observeFrame(link.frameWithTCPHeaderAndAck(q, false, 500, testTCPACK, 900), 10)

	// A slot opens. The next captured segment repeats only the query prefix.
	tr.observeFrame(tcpTestPeer(0).frameWithTCPHeader(nil, false, 100, testTCPRST), 20)
	tr.observeFrame(link.frameWithTCPHeaderAndAck(q[:2], false, 500, testTCPACK, 900), 30)
	end := 500 + uint32(len(q))
	tr.observeFrame(link.frameWithTCPHeaderAndAck(nil, false, end, testTCPRST|testTCPACK, 900), 40)
	tr.observeFrame(link.frameWithTCPHeaderAndAck(r, true, 900, testTCPACK, end), 50)
	require.Empty(t, tr.snapshot(50))
	expired := link.tcpFlow("admitted.example", dnsmessage.TypeA, 10+queryTimeoutUsec, 0)
	expired.TimedOut = true
	require.Equal(t, []Flow{expired}, tr.snapshot(10+queryTimeoutUsec))
}
