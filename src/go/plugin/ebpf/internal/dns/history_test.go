// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

type recordEvents func(Event)

func (f recordEvents) Record(e Event)             { f(e) }
func (recordEvents) Checkpoint(HistoryCheckpoint) {}

func TestHistoryReplyDetails(t *testing.T) {
	// EDNS OPT with extended response code 1 (upper eight bits).
	opt := []byte{0, 0, 41, 4, 0xd0, 1, 0, 0, 0, 0, 0}
	address := []byte{0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 30, 0, 4, 192, 0, 2, 1}
	for _, tc := range []struct {
		name      string
		header    dnsmessage.RCode
		answer    []byte
		opt       []byte
		truncated bool
		wantCode  uint16
		wantCount uint16
	}{
		{name: "success with zero answers"},
		{
			name:      "extended code with answer",
			header:    dnsmessage.RCodeNameError,
			answer:    address,
			opt:       opt,
			wantCode:  19,
			wantCount: 1,
		},
		{
			name:      "truncated with no complete OPT",
			opt:       opt[:8],
			truncated: true,
			wantCode:  UnknownResponseCode,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const firstWall = 1730000000123456
			const replyWall = firstWall - 1_000_000
			link := testLink{client: clientIPv6, server: serverIPv6, ipVersion: 6, protocol: protocolUDP}
			query := dnsMessage(t, 12, "Synthetic.Example.", dnsmessage.TypeAAAA, false, 0)
			reply := dnsMessage(t, 12, "synthetic.example.", dnsmessage.TypeAAAA, true, tc.header)
			if tc.truncated {
				reply[2] |= 0x02 // TC
			}
			if tc.answer != nil {
				binary.BigEndian.PutUint16(reply[6:], 1) // ANCOUNT
				reply = append(reply, tc.answer...)
			}
			if tc.opt != nil {
				binary.BigEndian.PutUint16(reply[10:], 1) // ARCOUNT
				reply = append(reply, tc.opt...)
			}
			var events []Event
			var flows tracker
			wall := int64(firstWall)
			flows.setHistorySink(recordEvents(func(event Event) { events = append(events, event) }), func() int64 { return wall })
			flows.observeFrame(link.frame(query, false), 100)
			wall += 5
			flows.observeFrame(link.frame(query, false), 105) // Retry keeps the first observation.
			wall = replyWall                                  // A backwards wall-clock change does not affect latency.
			replyFrame := link.frame(reply, true)
			flows.observeFrame(replyFrame, 117)
			wall++
			flows.observeFrame(replyFrame, 118) // Duplicate reply.
			clear(replyFrame)
			require.Equal(t, []Event{{
				StartUsec:     firstWall,
				TimestampUsec: replyWall,
				MonotonicUsec: 117,
				LatencyUsec:   17,
				LatencyBucket: 4, // (16, 32] µs
				ServerIP:      serverIPv6,
				ClientIP:      clientIPv6,
				Domain:        "synthetic.example",
				ClientPort:    12345,
				QueryType:     uint16(dnsmessage.TypeAAAA),
				RCode:         tc.wantCode,
				AnswerCount:   tc.wantCount,
				Protocol:      protocolUDP,
				IPVersion:     6,
				Truncated:     tc.truncated,
			}}, events)
			rows := flows.snapshot(118)
			require.Len(t, rows, 1)
			require.EqualValues(t, tc.header, rows[0].RCode)
			require.EqualValues(t, 17, rows[0].LatencyUsec)
			require.EqualValues(t, 1, flows.stats.LatencyBuckets[4])
		})
	}
}

func TestHistoryTCPRepliesSharingObservationTime(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolTCP}
	requests := tcpPayload(
		dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, false, 0),
		dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, false, 0),
	)
	replies := tcpPayload(
		dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, true, 0),
		dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, true, 0),
	)

	const requestWall = 1730000000999989
	var flows tracker
	var events []Event
	wall := int64(requestWall)
	clockReads := 0
	flows.setHistorySink(recordEvents(func(event Event) { events = append(events, event) }), func() int64 {
		clockReads++
		return wall
	})
	flows.observeFrame(link.frameWithTCPHeader(requests, false, 500, testTCPACK), 100)
	wall += 10 // Both replies land on the last microsecond of a second.
	flows.observeFrame(link.frameWithTCPHeader(replies, true, 900, testTCPACK), 110)
	require.Equal(t, 2, clockReads)
	require.Len(t, events, 2)
	require.Equal(t, "second.example", events[0].Domain)
	require.Equal(t, "first.example", events[1].Domain)
	for _, event := range events {
		require.EqualValues(t, requestWall, event.StartUsec)
		require.Equal(t, wall, event.TimestampUsec)
		require.EqualValues(t, 110, event.MonotonicUsec)
		require.EqualValues(t, 10, event.LatencyUsec)
		require.EqualValues(t, protocolTCP, event.Protocol)
	}
}

func TestHistoryDeadlineAfterLiveWindow(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	const firstWall = 1730000000000000
	var flows tracker
	var events []Event
	wall := int64(firstWall)
	flows.setHistorySink(recordEvents(func(event Event) { events = append(events, event) }), func() int64 { return wall })

	flows.observeFrame(link.frame(dnsMessage(t, 1, "first.example.", dnsmessage.TypeA, false, 0), false), 100)
	wall += 10
	flows.observeFrame(link.frame(dnsMessage(t, 2, "second.example.", dnsmessage.TypeAAAA, false, 0), false), 110)
	// Let both deadlines age out of the live window before the next scan.
	const late = 30_000_000
	wall += 60_000_000 // The later wall clock does not redefine either deadline.
	flows.observeFrame(nil, late)
	require.Empty(t, flows.snapshot(late+1))
	require.EqualValues(t, 2, flows.stats.Expirations)
	require.Equal(t, []Event{
		{
			StartUsec:     firstWall,
			TimestampUsec: firstWall + 5_000_000,
			MonotonicUsec: 5_000_100,
			ServerIP:      serverIPv4,
			ClientIP:      clientIPv4,
			Domain:        "first.example",
			ClientPort:    12345,
			QueryType:     uint16(dnsmessage.TypeA),
			Protocol:      protocolUDP,
			IPVersion:     4,
			TimedOut:      true,
		},
		{
			StartUsec:     firstWall + 10,
			TimestampUsec: firstWall + 5_000_010,
			MonotonicUsec: 5_000_110,
			ServerIP:      serverIPv4,
			ClientIP:      clientIPv4,
			Domain:        "second.example",
			ClientPort:    12345,
			QueryType:     uint16(dnsmessage.TypeAAAA),
			Protocol:      protocolUDP,
			IPVersion:     4,
			TimedOut:      true,
		},
	}, events)
}

func TestHistoryLiveRingOverwriteAndDisabledCapture(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	query := link.frame(dnsMessage(t, 1, "repeated.example.", dnsmessage.TypeA, false, 0), false)
	reply := link.frame(dnsMessage(t, 1, "repeated.example.", dnsmessage.TypeA, true, 0), true)
	var flows tracker
	clockReads := 0
	clock := func() int64 {
		clockReads++
		return 1730000000000000 + int64(clockReads)
	}

	flows.setHistorySink(nil, clock)
	flows.observeFrame(query, 100)
	flows.observeFrame(reply, 101)
	require.Zero(t, clockReads)

	// A query that was pending before enabling still counts in live and charts.
	flows.observeFrame(query, 102)
	eventCount := 0
	flows.setHistorySink(recordEvents(func(Event) { eventCount++ }), clock)
	flows.observeFrame(reply, 103)
	require.Zero(t, eventCount)
	const exchanges = flowLimit + 10
	for i := range exchanges {
		now := uint64(104 + 2*i)
		flows.observeFrame(query, now)
		flows.observeFrame(reply, now+1)
	}
	require.Equal(t, exchanges, eventCount)
	require.Len(t, flows.snapshot(104+2*exchanges), flowLimit)
	require.EqualValues(t, exchanges+2, flows.stats.Replies[RCodeSuccess])
}

func TestHistoryCheckpointExcludesPendingWallDeadlines(t *testing.T) {
	const firstWall = 1730000000123456
	const firstMono = 100
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	query := link.frame(dnsMessage(t, 12, "pending.example.", dnsmessage.TypeA, false, 0), false)
	var flows tracker
	var events []Event
	wall := int64(firstWall)
	flows.setHistorySink(recordEvents(func(event Event) { events = append(events, event) }), func() int64 { return wall })
	flows.observeFrame(query, firstMono)

	deadline := int64(firstWall + QueryTimeoutUsec)
	// The wall sample crossed the deadline while the monotonic expiry is still pending.
	wall = deadline + 1
	flows.snapshot(firstMono + QueryTimeoutUsec - 1)
	require.Empty(t, events)
	require.Equal(t, HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: deadline, SocketStatsThroughUsec: wall + 2, Stats: flows.stats,
	}, flows.historyCheckpoint(wall, wall+2))

	// A forward wall step does not extend proof past the pending timeout.
	wall += 60_000_000
	require.Equal(t, deadline, flows.historyCheckpoint(wall, wall).VerifiedThroughUsec)
	flows.snapshot(firstMono + QueryTimeoutUsec)
	require.Len(t, events, 1)
	require.True(t, events[0].TimedOut)
	require.Equal(t, deadline, events[0].TimestampUsec)
	require.Equal(t, HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: wall, SocketStatsThroughUsec: wall, Stats: flows.stats,
	}, flows.historyCheckpoint(wall, wall))
}

func TestSocketStatsWallBounds(t *testing.T) {
	origin := time.Unix(1_730_000_000, 0)
	sample := func(wall, begin, end time.Duration) socketStatsClockSample {
		return socketStatsClockSample{
			wall:  origin.Add(wall),
			begin: origin.Add(begin),
			end:   origin.Add(end),
		}
	}
	const sec = time.Second
	const us = time.Microsecond
	for _, test := range []struct {
		name                  string
		before, after         socketStatsClockSample
		wantFrom, wantThrough time.Duration
	}{
		{
			name:     "steady wall clock",
			before:   sample(10*sec, 10*sec, 10*sec),
			after:    sample(13*sec, 13*sec, 13*sec),
			wantFrom: 10 * sec, wantThrough: 13 * sec,
		},
		{
			name:     "rollback during getsockopt",
			before:   sample(10*sec, 10*sec, 10*sec),
			after:    sample(2*sec, 13*sec, 13*sec),
			wantFrom: -sec, wantThrough: 13 * sec,
		},
		{
			name:     "rollback with net wall progress",
			before:   sample(10*sec, 10*sec, 10*sec),
			after:    sample(11*sec, 13*sec, 13*sec),
			wantFrom: 8 * sec, wantThrough: 13 * sec,
		},
		{
			name:     "rollback since previous reset",
			before:   sample(8*sec, 10*sec, 10*sec),
			after:    sample(9*sec, 11*sec, 11*sec),
			wantFrom: -2 * sec, wantThrough: 10 * sec,
		},
		{
			name:     "forward clock step",
			before:   sample(10*sec, 10*sec, 10*sec),
			after:    sample(20*sec, 13*sec, 13*sec),
			wantFrom: 10 * sec, wantThrough: 20 * sec,
		},
		{
			name:     "delayed socket read with small wall sample skew",
			before:   sample(10*sec, 10*sec-us, 10*sec+us),
			after:    sample(20*sec-us, 20*sec-2*us, 20*sec),
			wantFrom: 10 * sec, wantThrough: 20*sec + us,
		},
		{
			// A wall reading near the end of the bracket can conceal a
			// step from 10s to 2s just after the earlier wall sample.
			name:     "long wall sample bracket can conceal an earlier timeout",
			before:   sample(10*sec, 10*sec, 10*sec),
			after:    sample(13*sec, 13*sec, 21*sec),
			wantFrom: 7 * sec, wantThrough: 21 * sec,
		},
		{
			name:     "possible timeout at the existing exclusive checkpoint",
			before:   sample(10*sec, 10*sec, 10*sec),
			after:    sample(13*sec, 13*sec, 18*sec),
			wantFrom: 10 * sec, wantThrough: 18 * sec,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			from, through := socketStatsWallBounds(sample(0, 0, 0), test.before, test.after)
			require.Equal(t, origin.Add(test.wantFrom).UnixMicro(), from)
			require.Equal(t, origin.Add(test.wantThrough).UnixMicro(), through)
		})
	}
}
