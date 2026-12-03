// SPDX-License-Identifier: GPL-3.0-or-later

// Package disk reads whole-device Linux block request latency histograms.
package disk

// Device identifies a whole disk and its current kernel disk sequence.
type Device struct {
	Major, Minor uint32
	Sequence     uint64
}

// BucketCount includes the power-of-two microsecond bounds and the overflow bucket.
const BucketCount = 24

type Snapshot struct {
	// Buckets contains each request in exactly one bucket. The finite upper
	// bounds are inclusive and range from 2 to 8388608 microseconds.
	Buckets        [BucketCount]uint64
	SumNanoseconds uint64
	// Dropped counts terminal completions for which a first issue cannot be
	// matched, including requests already issued when the device was enrolled.
	Dropped uint64
}

// Reader owns one probe attachment and its counters. Its owner serializes calls.
type Reader interface {
	// Read enrolls the device if needed and returns its cumulative histogram.
	Read(Device) (Snapshot, error)
	// Forget removes the device and invalidates its outstanding starts.
	Forget(Device) error
	// Close detaches the probes. It may be called more than once.
	Close()
}
