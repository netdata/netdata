// SPDX-License-Identifier: GPL-3.0-or-later

// Package cachestat reads host-wide Linux page-cache event counters.
package cachestat

// Snapshot holds cumulative counters from one attachment generation.
type Snapshot struct {
	MarkPageAccessed   uint64
	MarkBufferDirty    uint64
	AddToPageCacheLru  uint64
	AccountPageDirtied uint64
}

// Reader owns the probes and maps for one attachment generation. Its owner
// serializes Read and Close. Close may be called more than once.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}
