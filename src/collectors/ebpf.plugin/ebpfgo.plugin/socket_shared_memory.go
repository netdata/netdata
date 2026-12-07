package main

import (
	"github.com/netdata/netdata/src/collectors/ebpf.plugin/ebpfgo.plugin/libbpfloader"
)

// socketIntervalDelta returns the per-field difference between consecutive raw
// BPF counter readings.  Counter resets (current < prev) are clamped to zero.
func socketIntervalDelta(curr, prev ebpfSocketPublishApps) ebpfSocketPublishApps {
	clamp := func(c, p uint64) uint64 {
		if c >= p {
			return c - p
		}
		return 0
	}
	return ebpfSocketPublishApps{
		BytesSent:           clamp(curr.BytesSent, prev.BytesSent),
		BytesReceived:       clamp(curr.BytesReceived, prev.BytesReceived),
		CallTCPSent:         clamp(curr.CallTCPSent, prev.CallTCPSent),
		CallTCPReceived:     clamp(curr.CallTCPReceived, prev.CallTCPReceived),
		Retransmit:          clamp(curr.Retransmit, prev.Retransmit),
		CallUDPSent:         clamp(curr.CallUDPSent, prev.CallUDPSent),
		CallUDPReceived:     clamp(curr.CallUDPReceived, prev.CallUDPReceived),
		CallClose:           clamp(curr.CallClose, prev.CallClose),
		CallTCPV4Connection: clamp(curr.CallTCPV4Connection, prev.CallTCPV4Connection),
		CallTCPV6Connection: clamp(curr.CallTCPV6Connection, prev.CallTCPV6Connection),
		UpdateEverySec:      curr.UpdateEverySec,
	}
}

// configureSocketPublication is called before the socket collector starts.
// Only a slower SHM owner needs to combine socket samples between publishes.
func (s *ebpfSharedMemoryStore) configureSocketPublication(socketEvery, publishEvery uint32) {
	if publishEvery > socketEvery {
		s.mu.Lock()
		s.socketPublishEvery = publishEvery
		s.mu.Unlock()
	}
}

// UpdateSocketApps computes deltas from consecutive raw readings. A first
// observation establishes a baseline and an absent PID loses its baseline.
func (s *ebpfSharedMemoryStore) UpdateSocketApps(entries []libbpfloader.SocketPIDEntry, updateEverySec uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.socketPublishEvery == 0 {
		// In the legacy path each successful sample replaces the current delta.
		// A nil snapshot clears the socket rows while keeping the raw baseline.
		clear(s.socketData)
		if entries == nil {
			s.rebuildEntriesLocked()
			return
		}
	} else if entries == nil && updateEverySec == 0 {
		// The collection failure path already hid socket rows via
		// MarkSocketInactive. Keep pending deltas and their raw baseline.
		return
	}

	// A successful empty snapshot may also be nil, but it carries the
	// collector's interval and must evict the previous PIDs in mixed mode.
	s.activeModules |= ebpfgoSHMFlagSocket
	clear(s.nextPrevSocketData)
	for _, e := range entries {
		raw := ebpfSocketPublishApps{
			BytesSent:           e.BytesSent,
			BytesReceived:       e.BytesReceived,
			CallTCPSent:         e.CallTCPSent,
			CallTCPReceived:     e.CallTCPReceived,
			Retransmit:          e.Retransmit,
			CallUDPSent:         e.CallUDPSent,
			CallUDPReceived:     e.CallUDPReceived,
			CallClose:           e.CallClose,
			CallTCPV4Connection: e.CallTCPV4Connection,
			CallTCPV6Connection: e.CallTCPV6Connection,
			UpdateEverySec:      updateEverySec,
		}
		s.nextPrevSocketData[e.PID] = raw

		var delta ebpfSocketPublishApps
		if prev, ok := s.prevSocketData[e.PID]; ok {
			delta = socketIntervalDelta(raw, prev)
		}
		if s.socketPublishEvery != 0 {
			delta.add(s.socketData[e.PID])
			// Even when the cadences do not divide evenly, the reader
			// displays this entire delta over one nominal SHM interval.
			delta.UpdateEverySec = s.socketPublishEvery
		}
		s.socketData[e.PID] = delta
	}

	if s.socketPublishEvery != 0 && len(s.socketData) > len(s.nextPrevSocketData) {
		for pid := range s.socketData {
			if _, present := s.nextPrevSocketData[pid]; !present {
				delete(s.socketData, pid)
			}
		}
	}
	s.prevSocketData, s.nextPrevSocketData = s.nextPrevSocketData, s.prevSocketData
	s.rebuildEntriesLocked()
}

func (p *ebpfSocketPublishApps) add(delta ebpfSocketPublishApps) {
	p.BytesSent += delta.BytesSent
	p.BytesReceived += delta.BytesReceived
	p.CallTCPSent += delta.CallTCPSent
	p.CallTCPReceived += delta.CallTCPReceived
	p.Retransmit += delta.Retransmit
	p.CallUDPSent += delta.CallUDPSent
	p.CallUDPReceived += delta.CallUDPReceived
	p.CallClose += delta.CallClose
	p.CallTCPV4Connection += delta.CallTCPV4Connection
	p.CallTCPV6Connection += delta.CallTCPV6Connection
}
