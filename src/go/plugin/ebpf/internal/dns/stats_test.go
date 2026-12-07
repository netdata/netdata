// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
)

func TestQuestionStatsAtPendingLimit(t *testing.T) {
	udp := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	var tr tracker
	const start = 100
	query := dnsMessage(t, 0, "stats.example.", dnsmessage.TypeA, false, 0)
	for id := range pendingLimit {
		binary.BigEndian.PutUint16(query, uint16(id))
		tr.observeFrame(udp.frame(query, false), start)
	}
	// A repeated pending key remains an observed question but doesn't need a slot.
	tr.observeFrame(udp.frame(query, false), start)
	binary.BigEndian.PutUint16(query, pendingLimit)
	tr.observeFrame(udp.frame(query, false), start)

	for peer := range tcpDirectionLimit {
		tr.observeFrame(tcpTestPeer(peer).frameWithTCPHeader(nil, false, 99, testTCPSYN), start)
	}
	// The packet-aligned fallback observes the question even without an existing
	// TCP connection or room to create one.
	tcp := tcpTestPeer(tcpDirectionLimit)
	tr.observeFrame(tcp.frameWithTCPHeader(tcpPayload(query), false, 100, testTCPACK), start)
	require.Equal(t, Stats{Questions: pendingLimit + 3, PendingSkips: 2}, tr.stats)

	// A rejected key does not match, while one admitted key completes only once.
	skipped := dnsMessage(t, pendingLimit, "stats.example.", dnsmessage.TypeA, true, 0)
	admitted := dnsMessage(t, 0, "stats.example.", dnsmessage.TypeA, true, dnsmessage.RCodeNameError)
	tr.observeFrame(udp.frame(skipped, true), start+1)
	tr.observeFrame(udp.frame(admitted, true), start+2)
	tr.observeFrame(udp.frame(admitted, true), start+3)
	// The delayed scan still counts all expirations, even when the live rows
	// and the successful reply have both aged out.
	now := uint64(start + queryTimeoutUsec + flowTTLUsec + 1)
	require.Empty(t, tr.snapshot(now))
	expected := Stats{
		Questions:             pendingLimit + 3,
		Expirations:           pendingLimit - 1,
		PendingSkips:          2,
		Replies:               [rcodeCount]uint64{RCodeNameError: 1},
		LatencyBuckets:        [latency.BucketCount]uint64{0: 1},
		LatencySumNanoseconds: 2_000,
	}
	require.Equal(t, expected, tr.stats)
	require.Empty(t, tr.snapshot(now+1))
	require.Equal(t, expected, tr.stats)
}

func TestReplyStatsOutliveLiveRing(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	var tr tracker
	query := link.frame(dnsMessage(t, 0, "stats.example.", dnsmessage.TypeA, false, 0), false)
	reply := link.frame(dnsMessage(t, 0, "stats.example.", dnsmessage.TypeA, true, dnsmessage.RCodeServerFailure), true)
	for i := range flowLimit + 10 {
		now := uint64(1 + i*10)
		tr.observeFrame(query, now)
		tr.observeFrame(reply, now+4)
	}
	require.Len(t, tr.snapshot(10*(flowLimit+10)), flowLimit)
	require.Empty(t, tr.snapshot(10*(flowLimit+10)+flowTTLUsec))
	require.Equal(t, Stats{
		Questions:             flowLimit + 10,
		Replies:               [rcodeCount]uint64{RCodeServerFailure: flowLimit + 10},
		LatencyBuckets:        [latency.BucketCount]uint64{1: flowLimit + 10},
		LatencySumNanoseconds: 4_000 * (flowLimit + 10),
	}, tr.stats)
}

func TestTCPReassemblyDiscardStats(t *testing.T) {
	t.Run("buffer budget", func(t *testing.T) {
		var tr tracker
		const size = 1 << 15
		for i := range tcpBufferBudget / size {
			tr.observeFrame(tcpTestPeer(i).frameWithTCPHeader([]byte{0x80, 0}, true, 100, testTCPACK), 1)
		}
		link := tcpTestPeer(1000)
		domain := "buffer-budget.example."
		query := tcpPayload(dnsMessage(t, 12, domain, dnsmessage.TypeA, false, 0))
		reply := tcpPayload(dnsMessage(t, 12, domain, dnsmessage.TypeA, true, 0))
		tr.observeFrame(link.frameWithTCPHeader(query, false, 500, testTCPACK), 2)
		tr.observeFrame(link.frameWithTCPHeader([]byte{0, 40, 0}, true, 100, testTCPACK), 3)
		require.EqualValues(t, 1, tr.stats.ReassemblyDiscards)
		tr.observeFrame(link.frameWithTCPHeader([]byte{0}, true, 105, testTCPACK), 4)
		require.EqualValues(t, 2, tr.stats.ReassemblyDiscards)
		tr.observeFrame(link.frameWithTCPHeader(append(make([]byte, 39), reply...), true, 103, testTCPACK), 5)
		require.EqualValues(t, 2, tr.stats.ReassemblyDiscards)
		require.EqualValues(t, 1, tr.stats.Replies[RCodeSuccess])
		require.Len(t, tr.snapshot(5), 1)
		tr.snapshot(5 + queryTimeoutUsec)
		require.EqualValues(t, 2, tr.stats.ReassemblyDiscards)
	})

	t.Run("reorder window and ranges", func(t *testing.T) {
		link := tcpTestPeer(1)
		var tr tracker
		tr.observeFrame(link.frameWithTCPHeader(nil, true, 99, testTCPSYN|testTCPACK), 1)
		tr.observeFrame(link.frameWithTCPHeader([]byte{1}, true, 100+tcpWindowBytes, testTCPACK), 2)
		require.EqualValues(t, 1, tr.stats.ReassemblyDiscards)
		for i := range tcpSegmentLimit {
			tr.observeFrame(link.frameWithTCPHeader([]byte{1}, true, uint32(101+2*i), testTCPACK), 3)
		}
		// The repeated bytes still fit at the slot limit.
		tr.observeFrame(link.frameWithTCPHeader([]byte{1}, true, 101, testTCPACK), 4)
		require.EqualValues(t, 1, tr.stats.ReassemblyDiscards)
		tr.observeFrame(link.frameWithTCPHeader([]byte{1}, true, 101+2*tcpSegmentLimit, testTCPACK), 5)
		require.EqualValues(t, 2, tr.stats.ReassemblyDiscards)
		tr.snapshot(5 + queryTimeoutUsec)
		require.EqualValues(t, 2, tr.stats.ReassemblyDiscards)
	})

	t.Run("aligned fallback tail", func(t *testing.T) {
		var tr tracker
		for i := range tcpDirectionLimit {
			tr.observeFrame(tcpTestPeer(i).frameWithTCPHeader(nil, false, 99, testTCPSYN), 1)
		}
		link := tcpTestPeer(tcpDirectionLimit)
		query := tcpPayload(dnsMessage(t, 4, "aligned.example.", dnsmessage.TypeA, false, 0))
		reply := tcpPayload(dnsMessage(t, 4, "aligned.example.", dnsmessage.TypeA, true, 0))
		tr.observeFrame(link.frameWithTCPHeader(nil, false, 99, testTCPSYN), 2)
		require.Zero(t, tr.stats.ReassemblyDiscards)
		tr.observeFrame(link.frameWithTCPHeader(append(query, 0), false, 100, testTCPACK), 3)
		tr.observeFrame(link.frameWithTCPHeader(reply, true, 400, testTCPACK), 4)
		require.EqualValues(t, 1, tr.stats.ReassemblyDiscards)
		require.EqualValues(t, 1, tr.stats.Questions)
		require.EqualValues(t, 1, tr.stats.Replies[RCodeSuccess])
	})
}

func TestReplyStatsUseEDNSCode(t *testing.T) {
	// OPT followed by a glue record. The answer and authority also use a
	// compressed owner, so a scan must walk the declared RR lengths.
	opt := []byte{0, 0, 41, 4, 0xd0, 1, 0, 0, 0, 0, 0}
	address := []byte{0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 30, 0, 4, 192, 0, 2, 1}
	literalDotOwner := append([]byte{3, 'a', '.', 'b', 0}, address[2:]...)
	for _, tc := range []struct {
		name      string
		header    dnsmessage.RCode
		truncated bool
		answers   [][]byte
		authority [][]byte
		extra     [][]byte
		want      int
	}{
		{name: "header success", want: RCodeSuccess},
		{name: "header refused", header: dnsmessage.RCodeRefused, want: RCodeRefused},
		{name: "header other", header: dnsmessage.RCodeNotImplemented, want: RCodeOther},
		{name: "truncated classic", truncated: true, want: RCodeSuccess},
		{name: "ordinary glue without OPT", extra: [][]byte{address}, want: RCodeSuccess},
		{name: "EDNS code with zero header", extra: [][]byte{opt}, want: RCodeOther},
		{name: "EDNS code with NXDOMAIN header", header: dnsmessage.RCodeNameError, extra: [][]byte{opt}, want: RCodeOther},
		{name: "EDNS after answers and authority", answers: [][]byte{address}, authority: [][]byte{address},
			extra: [][]byte{opt, address}, want: RCodeOther},
		{name: "literal dot in additional owner", extra: [][]byte{literalDotOwner, opt}, want: RCodeOther},
		{name: "truncated with OPT", truncated: true, extra: [][]byte{opt}, want: RCodeOther},
		{name: "truncated OPT header", truncated: true, extra: [][]byte{opt[:8]}, want: RCodeUnknown},
		{name: "truncated before advertised OPT", truncated: true, answers: [][]byte{address[:12]},
			extra: [][]byte{nil}, want: RCodeUnknown},
		{name: "duplicate OPT", extra: [][]byte{opt, opt}, want: RCodeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
			var tr tracker
			query := dnsMessage(t, 13, "stats.example.", dnsmessage.TypeA, false, 0)
			reply := dnsMessage(t, 13, "stats.example.", dnsmessage.TypeA, true, tc.header)
			if tc.truncated {
				reply[2] |= 0x02 // TC
			}
			for i, section := range [][][]byte{tc.answers, tc.authority, tc.extra} {
				binary.BigEndian.PutUint16(reply[6+2*i:], uint16(len(section)))
				for _, rr := range section {
					reply = append(reply, rr...)
				}
			}
			tr.observeFrame(link.frame(query, false), 1)
			tr.observeFrame(link.frame(reply, true), 4)
			var replies [rcodeCount]uint64
			replies[tc.want] = 1
			require.Equal(t, Stats{
				Questions:             1,
				Replies:               replies,
				LatencyBuckets:        [latency.BucketCount]uint64{1: 1},
				LatencySumNanoseconds: 3_000,
			}, tr.stats)
			rows := tr.snapshot(4)
			require.Len(t, rows, 1)
			require.EqualValues(t, tc.header, rows[0].RCode)
		})
	}
}
