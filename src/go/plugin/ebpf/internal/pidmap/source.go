// SPDX-License-Identifier: GPL-3.0-or-later

// Package pidmap reads TGID counter maps for PID attribution.
package pidmap

import "context"

type Sample[C any] struct {
	PID      uint32
	Counters C
}

// Source reads one attachment's TGID map. Probes insert keys and update counters.
// The collector serializes these operations and is the sole deleter. It removes
// confirmed exits after ReadPIDs finishes so traversal can rely on stable keys.
type Source[C any] interface {
	// ReadPIDs returns a complete scan or an error. The slice is valid until the
	// next ReadPIDs call.
	ReadPIDs(context.Context) ([]Sample[C], error)
	ReadPID(uint32) (C, error)
	DeletePID(uint32) error
}
