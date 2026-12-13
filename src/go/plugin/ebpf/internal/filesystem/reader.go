// SPDX-License-Identifier: GPL-3.0-or-later

// Package filesystem reads host-wide histograms of filesystem method durations.
package filesystem

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
)

// Each of five filesystem drivers has four operation histograms. NFSv3 and
// NFSv4 can attach different methods to the same open histogram.
const Slots = 20

// ErrUnavailable means the running kernel cannot trace this particular method.
var ErrUnavailable = errors.New("filesystem method unavailable")

type Snapshot struct {
	Buckets        [latency.BucketCount]uint64
	SumNanoseconds uint64
}

type Link interface {
	Close()
}

// Reader keeps counters for the lifetime of the job, including while a target
// is detached. Its owner serializes all reads and attachment changes.
type Reader interface {
	Attach(symbol string, slot int) (Link, error)
	Read(slot int) (Snapshot, error)
	Close()
}
