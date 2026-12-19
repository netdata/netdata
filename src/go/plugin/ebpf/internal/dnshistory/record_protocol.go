// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// The recording socket is strictly request/reply. Only one batch can be in
// flight. A receipt releases that batch, but only its settled prefix is final.
const (
	recordMagic    = 0x444e5303 // DNS, protocol version 3
	recordLimit    = 256 << 10
	batchLimit     = 128
	unsettledLimit = 4096
	maxDomain      = 4 * 255 // printable escaped DNS name
)

const (
	recordHello uint8 = iota + 1
	recordPrepare
	recordEvents
	recordCheckpoint
	recordFinish
	recordReceipt
)

var errProtocol = errors.New("invalid DNS history protocol frame")

type recordHeader struct {
	Magic             uint32
	Kind              uint8
	Session, Sequence uint64
	Size              uint32
}

type recordingState struct {
	Generation             uint64
	Start, Safe, High, Off int64
	Policy                 eventjournal.Policy
	Startup                uint8
}

type recordingMark struct {
	At, Through             int64
	Revision                uint64
	ClockFrom, ClockThrough int64
	FirstRejected, Recover  int64
	Loss                    uint8
}

type recordingReceipt struct {
	Ready                       uint8
	Generation, Revision, Epoch uint64
	After, Before               int64
	Synced, Rejected, Uncertain uint64
}

func (a recordingReceipt) settled() uint64 { return a.Synced + a.Rejected + a.Uncertain }

func (a recordingReceipt) valid(prev recordingReceipt, attempted uint64) bool {
	if a.Ready > 1 || a.Synced < prev.Synced || a.Rejected < prev.Rejected || a.Uncertain < prev.Uncertain {
		return false
	}
	// Subtractions avoid overflow on a malformed cumulative receipt.
	if a.Synced > attempted || a.Rejected > attempted-a.Synced || a.Uncertain > attempted-a.Synced-a.Rejected {
		return false
	}
	// At the outstanding limit the owner must settle writes in this reply.
	if attempted-a.settled() >= unsettledLimit {
		return false
	}
	if a.Generation == 0 {
		return a.Before == 0 && a.After == 0 && a.Revision == 0 && a.Epoch == 0
	}
	return a.Ready == 1 && a.Before > a.After && a.After > 0
}

type recordSocket struct {
	io.ReadWriter
	session, seq uint64
	buf          []byte
}

func (c *recordSocket) send(kind uint8, data []byte) error {
	if len(data) > recordLimit {
		return errProtocol
	}
	h := recordHeader{recordMagic, kind, c.session, c.seq, uint32(len(data))}
	if err := binary.Write(c, binary.LittleEndian, h); err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	n, err := c.Write(data)
	if err == nil && n != len(data) {
		return io.ErrShortWrite
	}
	return err
}

func (c *recordSocket) receive() (uint8, []byte, error) {
	var h recordHeader
	if err := binary.Read(c, binary.LittleEndian, &h); err != nil {
		return 0, nil, err
	}
	if h.Magic != recordMagic || h.Session == 0 || h.Sequence != c.seq || h.Size > recordLimit {
		return 0, nil, errProtocol
	}
	if c.session == 0 && h.Kind == recordHello {
		c.session = h.Session
	}
	if h.Session != c.session {
		return 0, nil, errProtocol
	}
	if cap(c.buf) < int(h.Size) {
		c.buf = make([]byte, h.Size)
	}
	buf := c.buf[:h.Size]
	_, err := io.ReadFull(c, buf)
	return h.Kind, buf, err
}

func encodeControl(v any) []byte {
	b, err := binary.Append(nil, binary.LittleEndian, v)
	if err != nil {
		panic(err)
	} // only fixed-size protocol structs
	return b
}

func decodeControl(data []byte, v any) bool {
	n, err := binary.Decode(data, binary.LittleEndian, v)
	return err == nil && n == len(data)
}

func flag(ok bool) uint8 {
	if ok {
		return 1
	}
	return 0
}

// Keep the per-event path free of reflection and preserve escaped DNS bytes.
func appendEvent(b []byte, e dns.Event) []byte {
	le := binary.LittleEndian
	b = le.AppendUint64(b, uint64(e.StartUsec))
	b = le.AppendUint64(b, uint64(e.TimestampUsec))
	b = le.AppendUint64(b, e.MonotonicUsec)
	b = le.AppendUint64(b, e.LatencyUsec)
	b = append(b, e.ServerIP[:]...)
	b = append(b, e.ClientIP[:]...)
	b = le.AppendUint16(b, e.ClientPort)
	b = le.AppendUint16(b, e.QueryType)
	b = le.AppendUint16(b, e.RCode)
	b = le.AppendUint16(b, e.AnswerCount)
	b = append(b, e.Protocol, e.IPVersion, byte(e.LatencyBucket), flag(e.TimedOut), flag(e.Truncated))
	b = le.AppendUint16(b, uint16(len(e.Domain)))
	return append(b, e.Domain...)
}

func decodeEvents(data []byte, buf *[batchLimit]dns.Event) ([]dns.Event, error) {
	le := binary.LittleEndian
	n := 0
	for len(data) > 0 {
		const fixed = 79
		if len(data) < fixed || n == len(buf) {
			return nil, errProtocol
		}
		size := int(le.Uint16(data[77:]))
		if size > maxDomain || len(data)-fixed < size || data[75] > 1 || data[76] > 1 || int(data[74]) >= latency.BucketCount ||
			(data[73] != 4 && data[73] != 6) || (data[72] != 6 && data[72] != 17) {
			return nil, errProtocol
		}
		buf[n] = dns.Event{
			StartUsec: int64(le.Uint64(data)), TimestampUsec: int64(le.Uint64(data[8:])),
			MonotonicUsec: le.Uint64(data[16:]), LatencyUsec: le.Uint64(data[24:]),
			ServerIP: [16]byte(data[32:48]), ClientIP: [16]byte(data[48:64]),
			ClientPort: le.Uint16(data[64:]), QueryType: le.Uint16(data[66:]), RCode: le.Uint16(data[68:]),
			AnswerCount: le.Uint16(data[70:]), Protocol: data[72], IPVersion: data[73], LatencyBucket: int(data[74]),
			TimedOut: data[75] != 0, Truncated: data[76] != 0, Domain: string(data[fixed : fixed+size]),
		}
		n++
		data = data[fixed+size:]
	}
	if n == 0 {
		return nil, errProtocol
	}
	return buf[:n], nil
}
