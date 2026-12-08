// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"container/list"
	"encoding/binary"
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

// Directions, questions and recent aligned replies retain the connection.
// Removing its tuple from the index leaves pending questions on their original deadlines.
type tcpConnection struct {
	key       endpoints
	refs      int
	aligned   *tcpQueryHandshake
	positions [2]tcpResetPosition
}

type tcpStreams struct {
	connections   map[endpoints]*tcpConnection
	byDirection   map[endpoints]*tcpStream
	byProgress    list.List // Active directions, oldest forward progress first.
	closed        list.List // FIN-closed directions, oldest close first.
	recentAligned list.List // Connections ordered by their last successful aligned exchange.
	buffered      int       // Owned payload capacity, including queued segments.
}

type tcpStream struct {
	connection *tcpConnection
	key        endpoints
	position   *list.Element
	progress   uint64
	next       uint32
	resetPos   *tcpResetPosition

	sawSYN, sawFIN, closed     bool
	initialSeq, synAck, finSeq uint32
	synDataLen                 uint32

	prefixByte byte
	halfPrefix bool
	message    []byte // A partial message; capacity equals its declared length.
	skip       int    // Remaining bytes of a message refused by the buffer budget.
	queued     []tcpSegment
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
	if c := streams.lookupConnection(key); c != nil {
		if c.aligned != nil && c.aligned.recent != nil {
			streams.releaseRecent(c)
		}
		delete(streams.connections, c.key)
	}
}

func (streams *tcpStreams) expire(now uint64) {
	for front := streams.recentAligned.Front(); front != nil; front = streams.recentAligned.Front() {
		c := front.Value.(*tcpConnection)
		if now-c.aligned.lastReply < queryTimeoutUsec {
			break
		}
		streams.releaseRecent(c)
	}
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
		streams.buffered -= cap(seg.buf)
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

// A direction may have gained a stream slot after the opening handshake.
// In that case the first aligned query can still identify a retransmission.
func (streams *tcpStreams) repeatedSYN(packet *transport, s *tcpStream) bool {
	if s != nil && s.sawSYN {
		return s.initialSeq == packet.sequence && (packet.flags&tcpACK == 0 || s.synAck == packet.ack)
	}
	return streams.matchesAlignedHandshake(packet)
}

func (t *tracker) observeTCP(packet *transport, payload []byte, now uint64) {
	if len(payload) == 0 && packet.flags&(tcpSYN|tcpRST|tcpFIN) == 0 {
		return
	}
	streams := &t.tcp
	key := packet.endpoints
	s := streams.byDirection[key]
	if packet.flags&tcpRST != 0 {
		streams.reset(packet)
		return
	}

	seq := packet.sequence
	syn := packet.flags&tcpSYN != 0
	if syn {
		packet.synDataLen = uint32(len(payload))
		if !streams.repeatedSYN(packet, s) {
			peer := streams.byDirection[key.reverse()]
			// A captured opening SYN already removed the previous server direction.
			if packet.flags&tcpACK == 0 || (s != nil && s.sawSYN) || !peer.matchesOpeningACK(packet.ack) {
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
				if t.observeAlignedTCP(packet, seq, payload, now) {
					t.stats.ReassemblyDiscards++
				}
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
		} else {
			conn.resumeAligned(packet)
		}
		conn.refs++
		s = &tcpStream{connection: conn, key: key, next: seq, sawSYN: syn, initialSeq: packet.sequence, progress: now,
			resetPos: conn.resetPosition(key)}
		if syn {
			s.synAck = packet.ack
			s.synDataLen = packet.synDataLen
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
			if !streams.queue(s, seq, payload) {
				t.stats.ReassemblyDiscards++
			}
		} else {
			t.consumeSegment(s, packet, seq, payload, now)
			for len(s.queued) > 0 && int32(s.queued[0].seq-s.next) <= 0 {
				seg := s.queued[0]
				s.queued[0] = tcpSegment{}
				s.queued = s.queued[1:]
				streams.buffered -= cap(seg.buf)
				t.consumeSegment(s, packet, seg.seq, seg.bytes(), now)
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
	if syn || s.closed || s.next != before {
		next := s.next
		if s.closed {
			next++ // The reassembly cursor stops at the last byte before FIN.
		}
		s.resetPos.observe(next, packet)
	}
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
			t.stats.ReassemblyDiscards++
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

// The first packet-aligned query supplies the handshake evidence for this connection.
// A pure SYN or an unmatched reply takes no slot.
type tcpQueryHandshake struct {
	recent              *list.Element
	lastReply           uint64
	clientSeq, synBytes uint32
	server, provisional tcpServerHandshake
	clientSYN           bool
}

type tcpServerHandshake struct {
	seq, ack uint32
	known    bool
}

func (h tcpServerHandshake) matches(packet *transport) bool {
	return h.known && h.seq == packet.sequence && h.ack == packet.ack
}

// Only the recent-reply cache still owns this connection. The first client
// data may belong to a reconnect whose opening packets were missed. Preserve
// the earlier handshake until an observed SYN-ACK confirms the new one.
func (c *tcpConnection) resumeAligned(packet *transport) {
	h := c.aligned
	if h == nil || h.recent == nil || c.refs != 1 {
		return
	}
	c.positions = [2]tcpResetPosition{}
	h.provisional = tcpServerHandshake{}
	if packet.destPort == dnsPort && packet.flags&(tcpSYN|tcpACK) == tcpACK {
		h.provisional = tcpServerHandshake{seq: packet.ack - 1, ack: packet.sequence, known: true}
	}
}

// A matched reply can release the last pending question between two exchanges.
func (streams *tcpStreams) rememberAlignedReply(c *tcpConnection, now uint64) {
	h := c.aligned
	h.lastReply = now
	if h.recent != nil {
		streams.recentAligned.MoveToBack(h.recent)
		return
	}
	if streams.recentAligned.Len() == pendingLimit {
		streams.releaseRecent(streams.recentAligned.Front().Value.(*tcpConnection))
	}
	c.refs++
	h.recent = streams.recentAligned.PushBack(c)
}

func (streams *tcpStreams) releaseRecent(c *tcpConnection) {
	streams.recentAligned.Remove(c.aligned.recent)
	c.aligned.recent = nil
	streams.releaseConnection(c)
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
	if h.server.matches(packet) {
		return true
	}
	if h.provisional.matches(packet) {
		h.server = h.provisional
		h.provisional = tcpServerHandshake{}
		h.clientSYN = false
		return true
	}
	if h.server.known {
		return false
	}
	if !h.clientSYN || packet.ack-(h.clientSeq+1) > h.synBytes {
		return false
	}
	h.server = tcpServerHandshake{seq: packet.sequence, ack: packet.ack, known: true}
	return true
}

// Only a decoded question with an available pending slot can acquire a
// connection when its packets have no reassembly slot.
func (streams *tcpStreams) alignedConnection(packet *transport, admit bool) *tcpConnection {
	if c := streams.lookupConnection(packet.endpoints); c != nil {
		if admit {
			c.resumeAligned(packet)
		}
		return c
	}
	if !admit {
		return nil
	}
	h := &tcpQueryHandshake{clientSeq: packet.sequence}
	if packet.flags&tcpSYN != 0 {
		h.clientSYN, h.synBytes = true, packet.synDataLen
	} else if packet.flags&tcpACK != 0 {
		// If this is the first ordinary query, its sequence and ACK identify
		// both halves of a retransmitted SYN-ACK.
		h.server = tcpServerHandshake{seq: packet.ack - 1, ack: packet.sequence, known: true}
	}
	c := &tcpConnection{key: packet.endpoints, aligned: h}
	streams.indexConnection(c)
	return c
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
