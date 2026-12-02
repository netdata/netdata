// SPDX-License-Identifier: GPL-3.0-or-later

// Package dcstat reads host-wide Linux directory-cache counters.
package dcstat

// Snapshot holds cumulative counters from one attachment generation.
type Snapshot struct {
	Reference uint64
	Slow      uint64
	Miss      uint64
}

// Reader owns the probes and maps for one attachment generation. Its owner
// serializes operations. Close may be called more than once.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}
