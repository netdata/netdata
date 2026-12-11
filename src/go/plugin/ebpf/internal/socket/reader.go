// SPDX-License-Identifier: GPL-3.0-or-later

// Package socket reads Linux per-process socket counters.
package socket

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"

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
	pidmap.Source[PIDSnapshot]
	RefreshTargets() error
	Close()
}
