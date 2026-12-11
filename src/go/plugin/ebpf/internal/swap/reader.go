// SPDX-License-Identifier: GPL-3.0-or-later

// Package swap reads logical Linux swap calls and optional workload attribution.
package swap

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"

// Snapshot contains cumulative calls since the probes attached.
type Snapshot struct {
	ReadCalls  uint64
	WriteCalls uint64
}

// Reader owns the probes and counters. Its owner serializes calls.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}

// ScopedReader uses the same bounded drain and proc observation contract as process.ScopedReader.
// Swap events use CgroupID for the charged folio's owner and Process and ImageID for the issuer.
type ScopedReader interface {
	Reader
	Drain() (process.Batch, error)
	SetWitnessReader(process.ProcReader) error

	// CgroupAttribution reports whether the kernel's folio owner layout is supported.
	CgroupAttribution() error
}
