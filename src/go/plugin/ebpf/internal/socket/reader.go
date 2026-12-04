// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket reads Linux host socket counters.
package socket

// Snapshot holds cumulative counters from one attachment generation. The stock
// entry probes count errors only when tcp_cleanup_rbuf receives a negative copy
// count. UDPErrors stays zero for this attachment mode.
// UDP sends count entries at INET dispatch, and receives count entries in the
// UDP protocol handlers. Both cover IPv4 and IPv6.
type Snapshot struct {
	TCPReceived    uint64
	TCPSent        uint64
	TCPErrors      uint64
	TCPClose       uint64
	TCPRetransmits uint64
	TCPConnectIPv4 uint64
	TCPConnectIPv6 uint64
	TCPAccepted    uint64
	UDPReceived    uint64
	UDPSent        uint64
	UDPErrors      uint64
	UDPAccepted    uint64
}

// Reader owns the probes and counters. Its owner serializes refresh, read and close.
// Close may be called more than once.
type Reader interface {
	RefreshTargets() error
	Read() (Snapshot, error)
	Close()
}
