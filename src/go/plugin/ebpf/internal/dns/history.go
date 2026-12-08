// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"encoding/binary"
	"strings"
	"time"
)

// Event is one tracked terminal transaction. Addresses have the same encoding
// as Flow. StartUsec and TimestampUsec are Unix microseconds. A reply uses
// its observation time. An expiry uses the request's wall time plus the fixed
// timeout, even if a later scan or clock adjustment changes when it is noticed.
// Latency, response code, answer count and truncation apply only to replies.
// MonotonicUsec is the terminal observation time on the acquisition clock.
// LatencyBucket indexes Stats.LatencyBuckets. AnswerCount is the count in
// the DNS header, including in truncated replies.
type Event struct {
	StartUsec     int64
	TimestampUsec int64
	MonotonicUsec uint64
	LatencyUsec   uint64
	LatencyBucket int
	ServerIP      [16]byte
	ClientIP      [16]byte
	Domain        string
	ClientPort    uint16
	QueryType     uint16
	RCode         uint16
	AnswerCount   uint16
	Protocol      uint8
	IPVersion     uint8
	TimedOut      bool
	Truncated     bool
}

// HistorySink receives terminal DNS events and capture checkpoints in reader order.
// Calls run under the capture lock and must not wait for storage.
type HistorySink interface {
	Record(Event)
	Checkpoint(HistoryCheckpoint)
}

// HistoryCheckpoint separates the wall sample and exclusive proof boundary
// from the upper wall bound of the socket drop counters. Pending expiries and
// evidence of repeated wall time can move the proof boundary earlier.
type HistoryCheckpoint struct {
	AtUsec                 int64
	VerifiedThroughUsec    int64
	SocketStatsThroughUsec int64
	Stats                  Stats
}

type socketStatsClockSample struct {
	wall       time.Time
	begin, end time.Time
}

// The previous sample precedes the last counter reset (or the initial bind).
// Across a single clock step, return the cut for earlier proof and the
// latest possible drop time for calculating the timeout horizon.
func socketStatsWallBounds(previous, before, after socketStatsClockSample) (int64, int64) {
	previousCut, previousCeiling := previous.wallBoundsTo(before)
	readCut, readCeiling := before.wallBoundsTo(after)
	return min(previousCut, readCut), max(previousCeiling, readCeiling)
}

func (start socketStatsClockSample) wallBoundsTo(finish socketStatsClockSample) (int64, int64) {
	maxElapsed := finish.end.Sub(start.begin)
	minElapsed := finish.begin.Sub(start.end)
	finishWall := finish.wall.UnixMicro()
	ceiling := max(finishWall, start.wall.Add(maxElapsed).UnixMicro())
	earliestStart := finish.wall.Add(-maxElapsed)
	// A backwards correction can occur even when the sampled wall time
	// advances. Use the minimum elapsed time to rule out sampling skew.
	if start.wall.Add(minElapsed).UnixMicro() > finishWall {
		return earliestStart.UnixMicro(), ceiling
	}
	// A long sampling bracket can conceal a rollback. A missed query's
	// timeout can invalidate earlier proof if it precedes the starting sample.
	if deadline := earliestStart.Add(QueryTimeoutUsec * time.Microsecond).UnixMicro(); deadline < start.wall.UnixMicro() {
		return deadline, ceiling
	}
	return finishWall, ceiling
}

func (t *tracker) historyCheckpoint(wall, socketStatsThrough int64) HistoryCheckpoint {
	through := wall
	if t.history != nil {
		// After expiry, the remaining starts can still produce timeouts.
		// A forward wall step can put their terminal times before this sample.
		for _, start := range t.history.starts {
			through = min(through, start+QueryTimeoutUsec)
		}
	}
	return HistoryCheckpoint{
		AtUsec: wall, VerifiedThroughUsec: through, SocketStatsThroughUsec: socketStatsThrough, Stats: t.stats,
	}
}

// Keep history starts separate so a disabled tracker stores only monotonic times.
type historyCapture struct {
	sink     HistorySink
	clock    func() int64
	starts   map[questionKey]int64
	wallUsec int64
}

func (t *tracker) setHistorySink(sink HistorySink, clock func() int64) {
	if sink == nil {
		t.history = nil
		return
	}
	t.history = &historyCapture{
		sink:   sink,
		clock:  clock,
		starts: make(map[questionKey]int64, pendingLimit),
	}
}

func (h *historyCapture) takeStart(key questionKey) (int64, bool) {
	start, ok := h.starts[key]
	delete(h.starts, key)
	return start, ok
}

func (h *historyCapture) reply(key questionKey, now, elapsed uint64, bucket int, code uint16, message []byte) {
	start, ok := h.takeStart(key)
	if !ok {
		return
	}
	event := key.historyEvent(start, h.wallUsec, now)
	event.LatencyUsec = elapsed
	event.LatencyBucket = bucket
	event.RCode = code
	event.AnswerCount = binary.BigEndian.Uint16(message[6:8])
	event.Truncated = binary.BigEndian.Uint16(message[2:4])&dnsTruncatedBit != 0
	h.sink.Record(event)
}

func (h *historyCapture) timeout(key questionKey, deadline uint64) {
	start, ok := h.takeStart(key)
	if !ok {
		return
	}
	event := key.historyEvent(start, start+QueryTimeoutUsec, deadline)
	event.TimedOut = true
	h.sink.Record(event)
}

func (key questionKey) historyEvent(start, terminal int64, monotonic uint64) Event {
	// The decoder's printable DNS escapes distinguish names that the live viewer renders alike.
	domain := key.domain
	if domain != "." {
		domain = strings.TrimSuffix(domain, ".")
	}
	return Event{
		StartUsec:     start,
		TimestampUsec: terminal,
		MonotonicUsec: monotonic,
		ServerIP:      key.server,
		ClientIP:      key.client,
		Domain:        domain,
		ClientPort:    key.clientPort,
		QueryType:     key.queryType,
		Protocol:      key.protocol,
		IPVersion:     key.ipVersion,
	}
}
