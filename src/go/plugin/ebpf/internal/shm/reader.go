// SPDX-License-Identifier: GPL-3.0-or-later

// Package shm reads native System V shared-memory syscall entry counters.
package shm

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"

// Snapshot contains cumulative syscall entries since the probes attached.
type Snapshot struct {
	Get uint64
	At  uint64
	Dt  uint64
	Ctl uint64
}

// Reader owns the probes and counters. Its owner serializes calls.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}

// ScopedReader adds events for the calling process and its unified cgroup.
type ScopedReader interface {
	Reader
	ReadScopeLoss() (process.ScopeLoss, error)
	Drain() (process.Batch, error)
	SetWitnessReader(process.ProcReader) error
}
