// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"container/list"
	"encoding/binary"
	"slices"
)

const (
	tcpFIN = 0x01
	tcpSYN = 0x02
	tcpRST = 0x04
	tcpACK = 0x10

	// Two directions per pending question. The shared payload budget allows
	// a 4 KiB fragmented message per pending slot, or fewer larger messages.
	tcpDirectionLimit = 2 * pendingLimit
	tcpBufferBudget   = 4096 * pendingLimit
	// Look ahead one maximum length-prefixed message. Bound bookkeeping even
	// when reordered segments carry only one byte each.
	tcpWindowBytes  = (1 << 16) - 1 + 2
	tcpSegmentLimit = 64
)

// Directions and unanswered questions retain the same connection. Removing
// its tuple from the index leaves the old questions on their timeout schedule.
type tcpConnection struct {
	key     endpoints
	refs    int
	aligned *tcpQueryHandshake
}

type tcpStreams struct {
	connections map[endpoints]*tcpConnection
	byDirection map[endpoints]*tcpStream
	byProgress  list.List // Active directions, oldest forward progress first.
	closed      list.List // FIN-closed directions, oldest close first.
	buffered    int       // Owned payload capacity, including queued segments.
}

type tcpStream struct {
	connection *tcpConnection
	key        endpoints
	position   *list.Element
	progress   uint64
	next       uint32

	sawSYN, sawFIN, closed     bool
	initialSeq, synAck, finSeq uint32
	synDataLen                 uint32

	prefixByte byte
	halfPrefix bool
	message    []byte // A partial message; capacity equals its declared length.
	skip       int    // Remaining bytes of a message refused by the buffer budget.
	queued     []tcpSegment
}

type tcpSegment struct {
	seq  uint32
	data []byte
}

func (streams *tcpStreams) lookupConnection(key endpoints) *tcpConnection {
	if c := streams.connections[key]; c != nil {
		return c
	}
	return streams.connections[key.reverse()]
}

func (streams *tcpStreams) indexConnection(c *tcpConnection) {
	if streams.connections == nil {
		streams.connections = make(map[endpoints]*tcpConnection)
	}
	streams.connections[c.key] = c
}

func (streams *tcpStreams) releaseConnection(c *tcpConnection) {
	c.refs--
	if c.refs == 0 && streams.connections[c.key] == c {
		delete(streams.connections, c.key)
	}
}

func (streams *tcpStreams) forgetConnection(key endpoints) {
	delete(streams.connections, key)
	delete(streams.connections, key.reverse())
}

func (streams *tcpStreams) expire(now uint64) {
	if len(streams.byDirection) == 0 {
		return
	}
	for _, queue := range [...]*list.List{&streams.byProgress, &streams.closed} {
		for front := queue.Front(); front != nil; front = queue.Front() {
			s := front.Value.(*tcpStream)
			if now-s.progress < queryTimeoutUsec {
				break
			}
			streams.remove(s)
		}
	}
}

func (streams *tcpStreams) remove(s *tcpStream) {
	if s == nil {
		return
	}
	streams.clearBuffers(s)
	streams.releaseConnection(s.connection)
	delete(streams.byDirection, s.key)
	if s.closed {
		streams.closed.Remove(s.position)
	} else {
		streams.byProgress.Remove(s.position)
	}
}

func (streams *tcpStreams) clearBuffers(s *tcpStream) {
	streams.buffered -= cap(s.message)
	s.message = nil
	for _, seg := range s.queued {
		streams.buffered -= len(seg.data)
	}
	s.queued = nil
	s.skip = 0
	s.halfPrefix = false
}

func (key endpoints) reverse() endpoints {
	key.source, key.destination = key.destination, key.source
	key.sourcePort, key.destPort = key.destPort, key.sourcePort
	return key
}

// A SYN-ACK can acknowledge the opening SYN and data carried on it.
func (s *tcpStream) matchesOpeningACK(ack uint32) bool {
	if s == nil || s.closed {
		return false
	}
	if !s.sawSYN {
		// The first client data may have been captured before the SYN-ACK.
		return ack == s.initialSeq
	}
	return ack-(s.initialSeq+1) <= s.synDataLen
}

func (streams *tcpStreams) startsConnection(packet *transport, s, peer *tcpStream) bool {
	if s == nil && peer == nil {
		return !streams.matchesAlignedHandshake(packet)
	}
	// A captured opening SYN already removed the previous server direction.
	// Preserve client data only for its own handshake.
	return packet.flags&tcpACK == 0 || (s != nil && s.sawSYN) || !peer.matchesOpeningACK(packet.ack)
}

func (t *tracker) observeTCP(packet *transport, payload []byte, now uint64) {
	if len(payload) == 0 && packet.flags&(tcpSYN|tcpRST|tcpFIN) == 0 {
		return
	}
	streams := &t.tcp
	key := packet.endpoints
	s := streams.byDirection[key]
	if packet.flags&tcpRST != 0 {
		streams.forgetConnection(key)
		streams.remove(s)
		streams.remove(streams.byDirection[key.reverse()])
		return
	}

	seq := packet.sequence
	syn := packet.flags&tcpSYN != 0
	if syn {
		synACK := packet.flags&tcpACK != 0
		if s == nil || !s.sawSYN || s.initialSeq != seq || (synACK && s.synAck != packet.ack) {
			peer := streams.byDirection[key.reverse()]
			if streams.startsConnection(packet, s, peer) {
				streams.forgetConnection(key)
				streams.remove(peer)
			}
			streams.remove(s)
			s = nil
		}
		seq++ // SYN precedes any payload in sequence space.
	}
	if s == nil {
		if !syn && len(payload) == 0 {
			return
		}
		if len(streams.byDirection) >= tcpDirectionLimit {
			oldest := streams.closed.Front()
			if oldest == nil {
				// Packet-aligned DNS remains observable even when all slots are active.
				t.observeAlignedTCP(packet, payload, now)
				return
			}
			streams.remove(oldest.Value.(*tcpStream))
		}
		if streams.byDirection == nil {
			streams.byDirection = make(map[endpoints]*tcpStream)
		}
		conn := streams.lookupConnection(key)
		if conn == nil {
			conn = &tcpConnection{key: key}
			streams.indexConnection(conn)
		}
		conn.refs++
		s = &tcpStream{connection: conn, key: key, next: seq, sawSYN: syn, initialSeq: packet.sequence, progress: now}
		if syn {
			s.synAck = packet.ack
			s.synDataLen = uint32(len(payload))
		}
		s.position = streams.byProgress.PushBack(s)
		streams.byDirection[key] = s
	}
	if s.closed {
		return
	}
	if packet.flags&tcpFIN != 0 {
		s.sawFIN = true
		s.finSeq = seq + uint32(len(payload))
	}

	before := s.next
	if len(payload) > 0 {
		if int32(seq-s.next) > 0 {
			streams.queue(s, seq, payload)
		} else {
			t.consumeSegment(s, packet, seq, payload, now)
			for len(s.queued) > 0 && int32(s.queued[0].seq-s.next) <= 0 {
				seg := s.queued[0]
				s.queued[0] = tcpSegment{}
				s.queued = s.queued[1:]
				streams.buffered -= len(seg.data)
				t.consumeSegment(s, packet, seg.seq, seg.data, now)
			}
		}
	}
	if s.sawFIN && s.next == s.finSeq {
		streams.clearBuffers(s)
		// Reject late retransmits while capacity permits. A half-close leaves
		// the peer direction active so its response can still finish.
		s.closed = true
		s.progress = now
		streams.byProgress.Remove(s.position)
		s.position = streams.closed.PushBack(s)
	} else if s.next != before {
		s.progress = now
		streams.byProgress.MoveToBack(s.position)
	}
}

func (streams *tcpStreams) queue(s *tcpStream, seq uint32, data []byte) {
	if uint64(seq-s.next)+uint64(len(data)) > tcpWindowBytes {
		return
	}
	i, same := slices.BinarySearchFunc(s.queued, seq, func(seg tcpSegment, pos uint32) int {
		return int(int32(seg.seq - pos))
	})
	if same {
		old := s.queued[i].data
		if len(old) >= len(data) || streams.buffered+len(data)-len(old) > tcpBufferBudget {
			return
		}
		streams.buffered -= len(old)
	} else {
		if len(s.queued) >= tcpSegmentLimit || streams.buffered+len(data) > tcpBufferBudget {
			return
		}
		s.queued = slices.Insert(s.queued, i, tcpSegment{})
	}
	// The capture socket reuses its frame on the next read.
	copyData := make([]byte, len(data))
	copy(copyData, data)
	s.queued[i] = tcpSegment{seq: seq, data: copyData}
	streams.buffered += len(data)
}

func (t *tracker) consumeSegment(s *tcpStream, packet *transport, seq uint32, data []byte, now uint64) {
	overlap := s.next - seq
	if overlap >= uint32(len(data)) {
		return
	}
	data = data[overlap:]
	s.next += uint32(len(data))

	for len(data) > 0 {
		if s.skip > 0 {
			n := min(s.skip, len(data))
			s.skip -= n
			data = data[n:]
			continue
		}
		if s.message != nil {
			n := min(cap(s.message)-len(s.message), len(data))
			s.message = append(s.message, data[:n]...)
			data = data[n:]
			if len(s.message) == cap(s.message) {
				t.observeMessage(packet, s.message, now, s.connection)
				t.tcp.buffered -= cap(s.message)
				s.message = nil
			}
			continue
		}

		var length int
		if s.halfPrefix {
			length = int(s.prefixByte)<<8 | int(data[0])
			s.halfPrefix = false
			data = data[1:]
		} else {
			data = t.completeTCPMessages(packet, data, now, s.connection)
			switch len(data) {
			case 0:
				return
			case 1:
				s.prefixByte, s.halfPrefix = data[0], true
				return
			}
			length = int(binary.BigEndian.Uint16(data))
			data = data[2:]
		}
		switch {
		case length <= len(data):
			t.observeMessage(packet, data[:length], now, s.connection)
			data = data[length:]
		case length > tcpBufferBudget-t.tcp.buffered:
			// Its length still gives us the boundary of the next message.
			s.skip = length - len(data)
			return
		default:
			s.message = make([]byte, len(data), length)
			copy(s.message, data)
			t.tcp.buffered += length
			return
		}
	}
}

// Without a direction slot, retain just the first query's handshake evidence
// while an answer is pending. A pure SYN or an unmatched reply takes no slot.
type tcpQueryHandshake struct {
	clientSeq, synBytes    uint32
	serverSeq, serverAck   uint32
	clientSYN, serverKnown bool
}

func (streams *tcpStreams) matchesAlignedHandshake(packet *transport) bool {
	client := packet.flags&tcpACK == 0
	key := packet.endpoints
	if !client {
		key = key.reverse()
	}
	c := streams.connections[key]
	if c == nil || c.aligned == nil {
		return false
	}
	h := c.aligned
	if client {
		return h.clientSYN && h.clientSeq == packet.sequence
	}
	if h.serverKnown {
		return h.serverSeq == packet.sequence && h.serverAck == packet.ack
	}
	if !h.clientSYN || packet.ack-(h.clientSeq+1) > h.synBytes {
		return false
	}
	h.serverSeq, h.serverAck, h.serverKnown = packet.sequence, packet.ack, true
	return true
}

func (t *tracker) observeAlignedTCP(packet *transport, payload []byte, now uint64) {
	if len(payload) < 2 {
		return
	}
	if conn := t.tcp.lookupConnection(packet.endpoints); conn != nil {
		t.completeTCPMessages(packet, payload, now, conn)
		return
	}
	if packet.destPort != dnsPort || len(t.pending) == pendingLimit {
		return
	}
	conn := &tcpConnection{key: packet.endpoints}
	t.completeTCPMessages(packet, payload, now, conn)
	if conn.refs == 0 {
		return
	}
	h := &tcpQueryHandshake{clientSeq: packet.sequence}
	if packet.flags&tcpSYN != 0 {
		h.clientSYN, h.synBytes = true, uint32(len(payload))
	} else if packet.flags&tcpACK != 0 {
		// If this is the first ordinary query, its sequence and ACK identify
		// both halves of a retransmitted SYN-ACK.
		h.serverSeq, h.serverAck, h.serverKnown = packet.ack-1, packet.sequence, true
	}
	conn.aligned = h
	t.tcp.indexConnection(conn)
}

// Complete messages already in the capture buffer need no reassembly allocation.
func (t *tracker) completeTCPMessages(packet *transport, data []byte, now uint64, conn *tcpConnection) []byte {
	for len(data) >= 2 {
		length := int(binary.BigEndian.Uint16(data))
		if length > len(data)-2 {
			break
		}
		t.observeMessage(packet, data[2:2+length], now, conn)
		data = data[2+length:]
	}
	return data
}
