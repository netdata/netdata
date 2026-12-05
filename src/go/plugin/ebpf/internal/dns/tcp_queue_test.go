// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTCPQueuedOverlapSharesSlotAtLimit(t *testing.T) {
	var streams tcpStreams
	var s tcpStream
	for i := range tcpSegmentLimit {
		streams.queue(&s, uint32(1+4*i), []byte("ab"))
	}
	require.Len(t, s.queued, tcpSegmentLimit)
	last := s.queued[len(s.queued)-1].seq
	streams.queue(&s, last+1, []byte("bc"))
	require.Len(t, s.queued, tcpSegmentLimit)
	require.Equal(t, "abc", string(s.queued[len(s.queued)-1].bytes()))

	// A distinct range still needs its own slot.
	used := streams.buffered
	streams.queue(&s, last+4, []byte("z"))
	require.Len(t, s.queued, tcpSegmentLimit)
	require.Equal(t, used, streams.buffered)
	streams.clearBuffers(&s)
	require.Zero(t, streams.buffered)
}

func TestTCPQueuedBridgeAtByteBudgetAcrossWrap(t *testing.T) {
	const otherBytes = tcpBufferBudget - 9
	streams := tcpStreams{buffered: otherBytes}
	s := tcpStream{next: math.MaxUint32 - 6}
	streams.queue(&s, s.next+2, []byte("abc"))
	streams.queue(&s, s.next+8, []byte("ghi"))
	require.Len(t, s.queued, 2)

	bridge := []byte("XdefY")
	streams.queue(&s, s.next+4, bridge)
	clear(bridge) // The capture socket can reuse its input immediately.
	require.Len(t, s.queued, 1)
	require.Equal(t, tcpBufferBudget, streams.buffered)
	require.Equal(t, s.next+2, s.queued[0].seq)
	require.Equal(t, "abcdefghi", string(s.queued[0].bytes()))

	streams.queue(&s, s.next+9, []byte("hij"))
	require.Len(t, s.queued, 1)
	require.Equal(t, tcpBufferBudget, streams.buffered)
	require.Equal(t, "abcdefghi", string(s.queued[0].bytes()))
	streams.clearBuffers(&s)
	require.Equal(t, otherBytes, streams.buffered)
}

func TestTCPQueuedRangeExtendsAtEitherEnd(t *testing.T) {
	const want = "abcdefghijklmnopqrstuvwxyz"
	s := tcpStream{next: math.MaxUint32 - 10}
	var streams tcpStreams
	// Extend from alternating sides, including shifts within reserved space.
	for _, span := range [][2]int{{10, 14}, {12, 16}, {10, 17}, {9, 11}, {8, 10}, {12, 15}, {2, 13}, {12, 23}} {
		streams.queue(&s, s.next+1+uint32(span[0]), []byte(want[span[0]:span[1]]))
		require.Len(t, s.queued, 1)
		seg := s.queued[0]
		start := int(seg.seq - s.next - 1)
		require.Equal(t, want[start:start+len(seg.bytes())], string(seg.bytes()))
		require.Equal(t, cap(seg.buf), streams.buffered)
	}

	// Merge several entries, with the largest in the middle.
	streams.queue(&s, s.next+1, []byte(want[:2]))
	streams.queue(&s, s.next+24, []byte(want[23:]))
	require.Len(t, s.queued, 3)
	streams.queue(&s, s.next+2, []byte(want[1:24]))
	require.Len(t, s.queued, 1)
	require.Equal(t, s.next+1, s.queued[0].seq)
	require.Equal(t, want, string(s.queued[0].bytes()))
	require.Equal(t, cap(s.queued[0].buf), streams.buffered)
	streams.clearBuffers(&s)
	require.Zero(t, streams.buffered)
}
