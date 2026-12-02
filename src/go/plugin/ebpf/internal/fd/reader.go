// SPDX-License-Identifier: GPL-3.0-or-later

// Package fd reads Linux host file descriptor call and error counters.
package fd

// Snapshot holds cumulative counters from one attachment generation.
// The open and close totals include their respective errors.
type Snapshot struct {
	Open        uint64
	OpenErrors  uint64
	Close       uint64
	CloseErrors uint64
}

// Reader owns the probes and maps for one attachment generation. Its owner
// serializes Read and Close calls. Close may be called more than once.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}
