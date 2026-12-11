// SPDX-License-Identifier: GPL-3.0-or-later

package dns

// Snapshot contains reader-lifetime totals and the bounded live viewer window.
type Snapshot struct {
	Flows []Flow
	Stats Stats
}

// Flow is a completed or timed-out DNS transaction. Addresses are in network
// byte order, with IPv4 occupying the first four bytes.
type Flow struct {
	TimestampUsec uint64
	LatencyUsec   uint64
	ServerIP      [16]byte
	ClientIP      [16]byte
	Domain        string
	ClientPort    uint16
	QueryType     uint16
	RCode         uint16
	Protocol      uint8
	IPVersion     uint8
	TimedOut      bool
}
