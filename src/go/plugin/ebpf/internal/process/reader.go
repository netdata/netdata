// SPDX-License-Identifier: GPL-3.0-or-later

// Package process reads host-wide Linux task lifecycle counters.
package process

// Snapshot contains cumulative events since the probes attached.
type Snapshot struct {
	Processes uint64
	Threads   uint64
	Exited    uint64
	Released  uint64
	Failed    uint64
}

// Reader owns the probes and their counters. Its owner serializes calls.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}
