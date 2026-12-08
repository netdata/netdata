// SPDX-License-Identifier: GPL-3.0-or-later

package dns

// A connection owns these positions across changes in reassembly admission.
// next includes consumed SYN and FIN. ack is the last cumulative acknowledgment
// seen from this sender. Either value can legitimately wrap to zero.
type tcpResetPosition struct {
	next, ack             uint32
	seen, hasACK, opening bool
}

func (c *tcpConnection) resetPosition(key endpoints) *tcpResetPosition {
	if key == c.key {
		return &c.positions[0]
	}
	return &c.positions[1]
}

func (p *tcpResetPosition) observe(next uint32, packet *transport) {
	if !p.seen || int32(next-p.next) > 0 {
		p.next, p.seen = next, true
		p.opening = packet.flags&(tcpSYN|tcpACK) == tcpSYN
	}
	if packet.flags&tcpACK != 0 && (!p.hasACK || int32(packet.ack-p.ack) > 0) {
		p.ack, p.hasACK = packet.ack, true
	}
}

// observeAlignedTCP reports a nonempty tail that required a reassembly slot.
func (t *tracker) observeAlignedTCP(packet *transport, seq uint32, payload []byte, now uint64) bool {
	tail := t.completeTCPMessages(packet, payload, now, nil)
	if len(tail) == len(payload) && packet.flags&(tcpSYN|tcpFIN) == 0 {
		return len(tail) != 0
	}
	c := t.tcp.lookupConnection(packet.endpoints)
	if c == nil {
		return len(tail) != 0
	}
	next := seq + uint32(len(payload))
	if packet.flags&tcpFIN != 0 {
		next++
	}
	c.resetPosition(packet.endpoints).observe(next, packet)
	return len(tail) != 0
}

func (streams *tcpStreams) reset(packet *transport) {
	key := packet.endpoints
	c := streams.lookupConnection(key)
	if c == nil {
		return
	}
	sender := c.resetPosition(key)
	peer := c.resetPosition(key.reverse())
	if !sender.matchesReset(packet, peer) {
		return
	}
	streams.forgetConnection(key)
	streams.remove(streams.byDirection[key])
	streams.remove(streams.byDirection[key.reverse()])
}

func (sender *tcpResetPosition) matchesReset(packet *transport, peer *tcpResetPosition) bool {
	// Use the observed contiguous position, or a more recent cumulative
	// acknowledgment if capture missed the corresponding sender data.
	expected := sender.next
	if peer.hasACK && (!sender.seen || int32(peer.ack-expected) > 0) {
		expected = peer.ack
	}
	if !sender.seen && !peer.hasACK {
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
	if !sender.hasACK {
		return !peer.seen || packet.ack == peer.next
	}
	last := sender.ack
	if !peer.seen || int32(peer.next-last) < 0 {
		return packet.ack == last
	}
	return packet.ack-last <= peer.next-last
}
