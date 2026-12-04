// SPDX-License-Identifier: GPL-3.0-or-later

// Package vfs reads native VFS completion counters.
package vfs

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"

// Operation identifies a group of VFS methods.
type Operation uint8

const (
	Read Operation = iota
	Write
	OpenFile
	Create
	Unlink
	Fsync
	OperationCount
)

// Snapshot contains cumulative completions since attachment. Reads and writes
// include scalar and vectored calls, and bytes sum their positive results.
type Snapshot struct {
	Calls, Errors         [OperationCount]uint64
	ReadBytes, WriteBytes uint64
}

// Reader owns the probes and counters. Its owner serializes calls.
type Reader interface {
	Read() (Snapshot, error)
	// FsyncError reports why sync completions are unavailable, if any.
	FsyncError() error
	Close()
}

// ScopedReader adds observations of the issuer and its unified cgroup at return.
type ScopedReader interface {
	Reader
	Drain() (process.Batch, error)
	SetWitnessReader(process.ProcReader) error
}
