// SPDX-License-Identifier: GPL-3.0-or-later

// Package tcpoutcome counts locally initiated TCP transport attempts across network namespaces.
package tcpoutcome

// Counters are cumulative for one attachment. A start and its outcome may fall in different samples.
type Counters struct {
	Started         uint64
	Established     uint64
	Refused         uint64
	TimedOut        uint64
	Unreachable     uint64
	LocalError      uint64
	ClosedPending   uint64
	OtherError      uint64
	UnknownOutcomes uint64
	OmittedDetails  uint64
}

// Reader owns its probes. The caller serializes access and publishes immutable views.
type Reader interface {
	Snapshot() (Counters, error)
	Recent() (*View, error)
	Close()
}
