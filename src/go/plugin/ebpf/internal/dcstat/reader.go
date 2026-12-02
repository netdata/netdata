// SPDX-License-Identifier: GPL-3.0-or-later

// Package dcstat reads Linux directory-cache counters with optional PID attribution.
package dcstat

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidmap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidring"
)

// Snapshot holds cumulative counters from one attachment generation.
type Snapshot struct {
	Reference uint64
	Slow      uint64
	Miss      uint64
}

// Reader owns the probes and maps for one attachment generation. Its owner
// serializes host reads and calls Close after the PID runner has exited, if
// started. Close may be called more than once.
type Reader interface {
	Read() (Snapshot, error)
	Close()
}

// PIDReader drains per-lookup events on kernels with BPF ring buffers.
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

// PIDAction identifies one lookup event in the PID ring wire protocol.
type PIDAction = pidring.Action

const (
	PIDReference PIDAction = iota
	PIDSlow
	PIDSlowMiss
)

type PIDEvent = pidring.Event
