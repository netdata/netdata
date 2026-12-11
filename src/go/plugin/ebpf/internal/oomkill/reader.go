// SPDX-License-Identifier: GPL-3.0-or-later

// Package oomkill reads Linux OOM victim marks from oom/mark_victim.
package oomkill

import "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"

// Reader owns the probe and reads its cumulative victim marks. Its owner serializes calls.
type Reader interface {
	Read() (uint64, error)
	Close()
}

// ScopedReader adds events for the victim process and its unified cgroup.
type ScopedReader interface {
	Reader
	Drain() (process.Batch, error)
	SetWitnessReader(process.ProcReader) error
}
