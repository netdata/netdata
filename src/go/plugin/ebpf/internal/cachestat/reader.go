// SPDX-License-Identifier: GPL-3.0-or-later

// Package cachestat reads Linux page-cache event counters.
package cachestat

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"

// Snapshot holds cumulative counters from one attachment generation.
type Snapshot struct {
	MarkPageAccessed   uint64
	MarkBufferDirty    uint64
	AddToPageCacheLru  uint64
	AccountPageDirtied uint64
}

// PIDSnapshot holds one TID's cumulative counters. Created is the kernel
// monotonic timestamp of map entry creation in nanoseconds.
type PIDSnapshot struct {
	TID      uint32
	TGID     uint32
	Comm     string
	Created  uint64
	Counters Snapshot
}

// Reader owns the probes and maps for one attachment generation. Its owner
// serializes all operations. Close may be called more than once.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}

// ThreadReader reads the released object's per-thread counter map.
type ThreadReader interface {
	Reader
	// ReadPIDs returns snapshots in ascending TID order. The returned slice is
	// owned by the reader and is valid until the next ReadPIDs call or Close.
	ReadPIDs() ([]PIDSnapshot, error)
	// DeleteTID deletes a map entry. An absent TID is already deleted.
	DeleteTID(tid uint32) error
}

// PIDMapReader reads the owned object's shared TGID counter map.
type PIDMapReader interface {
	Reader
	pidmap.Source[Snapshot]
}
