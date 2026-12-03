// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket reads Linux host and optional per-process socket counters.
package socket

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"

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

// PIDSnapshot holds cumulative socket counters for one process. Byte counters
// track positive TCP transfer results. The call counters track probe entries,
// including TCP receive cleanup calls.
type PIDSnapshot struct {
	BytesSent      uint64
	BytesReceived  uint64
	TCPSent        uint64
	TCPReceived    uint64
	UDPSent        uint64
	UDPReceived    uint64
	TCPClose       uint64
	TCPConnectIPv4 uint64
	TCPConnectIPv6 uint64
}

// Reader owns the probes and counters. Its owner serializes refresh, read and close.
// Close may be called more than once.
type Reader interface {
	RefreshTargets() error
	Read() (Snapshot, error)
	Close()
}

// PIDMapReader reads the TGID map from a PID-enabled attachment.
type PIDMapReader interface {
	Reader
	pidmap.Source[PIDSnapshot]
}
