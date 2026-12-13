// SPDX-License-Identifier: GPL-3.0-or-later

// Package fd reads Linux file descriptor counters and optional PID events.
package fd

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
)

// Snapshot holds cumulative counters from one attachment generation.
// The open and close totals include their respective errors.
type Snapshot struct {
	Open        uint64
	OpenErrors  uint64
	Close       uint64
	CloseErrors uint64
}

// Reader owns the probes and maps for one attachment generation. Its owner
// serializes host reads and calls Close after the PID runner has exited, if
// started. Close may be called more than once.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}

// PIDReader drains per-call events on kernels with BPF ring buffers.
type PIDReader interface {
	Reader
	// RunPIDs continuously drains bounded batches. One caller owns it and may
	// run it alongside Read. consume must finish before the next drain, and
	// must copy any events it needs after returning. Cancel and join before Close.
	RunPIDs(ctx context.Context, consume func([]PIDEvent)) error
}

type PIDSnapshot = pidmap.Sample[Snapshot]

// PIDMapReader reads a shared TGID counter map on kernels without BPF ring buffers.
type PIDMapReader interface {
	Reader
	pidmap.Source[Snapshot]
}

// PIDAction identifies one file descriptor event in the PID ring wire protocol.
type PIDAction = pidring.Action

const (
	PIDOpen PIDAction = iota
	PIDClose
)

type PIDEvent = pidring.Event
