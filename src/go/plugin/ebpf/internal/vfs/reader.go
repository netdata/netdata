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

// AppCounter identifies one executable generation of a thread group.
type AppCounter struct {
	Process     process.ProcessIdentity
	ImageID     uint64
	Counts      Snapshot
	CountsValid bool
	// LastNS is the latest accounted activity on CLOCK_MONOTONIC. Its
	// maximum uint64 value means an upper time bound is unavailable.
	LastNS uint64
	// TerminalNS is the kernel lifetime fence on CLOCK_MONOTONIC, or zero while live.
	TerminalNS uint64
}

type CgroupCounter struct {
	ID          uint64
	TerminalNS  uint64
	Counts      Snapshot
	CountsValid bool
}

type ScopeFailures struct {
	CgroupFailures        uint64
	AppFailures           uint64
	UnstableApps          uint64
	ImageLifetimeFailures uint64
	MissedLifetimeProbes  uint64
}

type Witness struct {
	Event       process.Event
	Counts      Snapshot
	CountsValid bool
}

type WitnessBatch struct {
	process.Batch // ring positions and witness loss
	Witnesses     []Witness
}

// ScopedReader accumulates completions by issuer and unified cgroup at return.
// A terminal row retains its final counts until the owner settles and deletes it.
// A key sampled during concurrent updates remains present with CountsValid unset.
type ScopedReader interface {
	Reader
	ReadApps() ([]AppCounter, error)
	ReadTerminalApps() ([]AppCounter, error)
	DeleteApp(process.ProcessIdentity, uint64) error
	DeleteCgroup(uint64) error
	ReadCgroups() ([]CgroupCounter, error)
	ScopeFailures() (ScopeFailures, error)
	Drain() (WitnessBatch, error)
	SetWitnessReader(process.ProcReader) error
}
