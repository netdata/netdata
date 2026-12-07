// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"slices"
	"sort"
)

// A queued range owns buf. Bytes before off and after len(buf) are spare
// capacity for extending either end; all of cap(buf) counts against the budget.
type tcpSegment struct {
	seq uint32
	off int
	buf []byte
}

func (seg tcpSegment) bytes() []byte { return seg.buf[seg.off:] }

func (seg tcpSegment) end() uint32 { return seg.seq + uint32(len(seg.bytes())) }

// extend preserves the old bytes at their sequence position in the larger range.
func (seg *tcpSegment) extend(seq uint32, size, budget int) {
	prefix := int(seg.seq - seq)
	off := seg.off - prefix
	if off >= 0 && off+size <= cap(seg.buf) {
		seg.buf = seg.buf[:off+size]
	} else {
		// Leave room on both sides so a series of small extensions doesn't
		// copy the entire range each time. Clip growth to the available budget.
		capacity := min(max(size, 2*cap(seg.buf)), tcpWindowBytes, budget)
		off = (capacity - size) / 2
		old := seg.bytes()
		if capacity == cap(seg.buf) {
			seg.buf = seg.buf[:off+size]
		} else {
			seg.buf = make([]byte, off+size, capacity)
		}
		copy(seg.buf[off+prefix:], old)
	}
	seg.seq, seg.off = seq, off
}

// queue reports whether the range fit within the reassembly limits.
func (streams *tcpStreams) queue(s *tcpStream, seq uint32, data []byte) bool {
	start := seq - s.next
	if uint64(start)+uint64(len(data)) > tcpWindowBytes {
		return false
	}
	end := start + uint32(len(data))
	// Offsets from next stay ordered even when TCP sequence numbers wrap.
	first := sort.Search(len(s.queued), func(i int) bool {
		return s.queued[i].end()-s.next > start
	})
	if first == len(s.queued) || s.queued[first].seq-s.next >= end {
		if len(s.queued) >= tcpSegmentLimit || streams.buffered+len(data) > tcpBufferBudget {
			return false
		}
		owned := make([]byte, len(data))
		copy(owned, data)
		s.queued = slices.Insert(s.queued, first, tcpSegment{seq: seq, buf: owned})
		streams.buffered += len(owned)
		return true
	}
	if s.queued[first].seq-s.next <= start && end <= s.queued[first].end()-s.next {
		return true // All bytes are already buffered.
	}

	// Only the intersecting ranges are replaced. Keep the largest as the
	// backing buffer so bridging a small range to a large one can reuse it.
	last, largest := first+1, first
	released := cap(s.queued[first].buf)
	for last < len(s.queued) && s.queued[last].seq-s.next < end {
		seg := s.queued[last]
		released += cap(seg.buf)
		if len(seg.bytes()) > len(s.queued[largest].bytes()) {
			largest = last
		}
		last++
	}
	begin := min(start, s.queued[first].seq-s.next)
	size := int(max(end, s.queued[last-1].end()-s.next) - begin)
	available := tcpBufferBudget - (streams.buffered - released)
	if size > available {
		return false
	}

	merged := s.queued[largest]
	// Preserve previously buffered bytes when retransmissions disagree.
	// The incoming data intersects the largest range, so only its prefix
	// and suffix can contribute bytes outside that range.
	prefix := max(0, int(int32(merged.seq-seq)))
	suffix := min(len(data), int(int32(merged.end()-seq)))
	merged.extend(s.next+begin, size, available)
	dst := merged.bytes()
	at := int(start - begin)
	copy(dst[at:], data[:prefix])
	copy(dst[at+suffix:], data[suffix:])
	for i := first; i < last; i++ {
		if i != largest {
			seg := s.queued[i]
			copy(dst[seg.seq-merged.seq:], seg.bytes())
		}
	}

	s.queued[first] = merged
	s.queued = slices.Delete(s.queued, first+1, last)
	streams.buffered += cap(merged.buf) - released
	return true
}
