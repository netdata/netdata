// SPDX-License-Identifier: GPL-3.0-or-later

package dns

// Zero is a valid acknowledgment after a sequence number wraps.
type tcpAcknowledgment struct {
	value uint32
	known bool
}

func (a *tcpAcknowledgment) observe(value uint32) {
	if !a.known || int32(value-a.value) > 0 {
		a.value, a.known = value, true
	}
}

// next includes any consumed SYN and FIN. peerACK is the cumulative
// acknowledgment this sender last issued for the opposite direction.
type tcpResetPosition struct {
	next    uint32
	peerACK tcpAcknowledgment
	seen    bool
	opening bool
}

func (c *tcpConnection) alignedPosition(key endpoints) *tcpResetPosition {
	if key == c.key {
		return &c.aligned.positions[0]
	}
	return &c.aligned.positions[1]
}

func (t *tracker) observeAlignedTCP(packet *transport, seq uint32, payload []byte, now uint64) {
	tail := t.completeTCPMessages(packet, payload, now, nil)
	if len(tail) == len(payload) && packet.flags&(tcpSYN|tcpFIN) == 0 {
		return
	}
	c := t.tcp.lookupConnection(packet.endpoints)
	if c == nil {
		return
	}
	if c.aligned == nil {
		c.aligned = &tcpAligned{}
	}
	p := c.alignedPosition(packet.endpoints)
	next := seq + uint32(len(payload))
	if packet.flags&tcpFIN != 0 {
		next++
	}
	if !p.seen || int32(next-p.next) >= 0 {
		p.next, p.seen = next, true
		p.opening = packet.flags&(tcpSYN|tcpACK) == tcpSYN
		if packet.flags&tcpACK != 0 {
			p.peerACK.observe(packet.ack)
		}
	}
}

func (streams *tcpStreams) resetPosition(c *tcpConnection, key endpoints) tcpResetPosition {
	if s := streams.byDirection[key]; s != nil {
		next := s.next
		if s.closed {
			next++ // A consumed FIN occupies one position beyond the last byte.
		}
		return tcpResetPosition{next: next, peerACK: s.peerACK, seen: true,
			opening: s.sawSYN && !s.closed && s.next == s.initialSeq+1+s.synDataLen}
	}
	if c.aligned != nil {
		return *c.alignedPosition(key)
	}
	return tcpResetPosition{}
}

func (streams *tcpStreams) reset(packet *transport) {
	key := packet.endpoints
	c := streams.lookupConnection(key)
	if c == nil {
		return
	}
	sender := streams.resetPosition(c, key)
	peer := streams.resetPosition(c, key.reverse())
	if !sender.matchesReset(packet, peer) {
		return
	}
	streams.forgetConnection(key)
	streams.remove(streams.byDirection[key])
	streams.remove(streams.byDirection[key.reverse()])
}

func (sender tcpResetPosition) matchesReset(packet *transport, peer tcpResetPosition) bool {
	// Use the observed contiguous position, or a more recent cumulative
	// acknowledgment if capture missed the corresponding sender data.
	expected := sender.next
	if peer.peerACK.known && (!sender.seen || int32(peer.peerACK.value-expected) > 0) {
		expected = peer.peerACK.value
	}
	if !sender.seen && !peer.peerACK.known {
		// A refusal of an opening SYN has only its acknowledgment as evidence.
		return peer.opening && packet.sequence == 0 && packet.flags&tcpACK != 0 && packet.ack == peer.next
	}
	if packet.sequence != expected {
		return false
	}
	if packet.flags&tcpACK == 0 {
		return true
	}
	// A current reset may acknowledge fewer bytes than we have captured in
	// flight. Bound its ACK by the sender's last ACK and observed peer data.
	if !sender.peerACK.known {
		return !peer.seen || packet.ack == peer.next
	}
	last := sender.peerACK.value
	if !peer.seen || int32(peer.next-last) < 0 {
		return packet.ack == last
	}
	return packet.ack-last <= peer.next-last
}
