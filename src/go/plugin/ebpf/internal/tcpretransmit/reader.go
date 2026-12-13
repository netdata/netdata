// SPDX-License-Identifier: GPL-3.0-or-later

// Package tcpretransmit observes sender retransmissions on local active TCP opens.
package tcpretransmit

import (
	"context"
	"errors"
)

// Counters are cumulative since attachment. Untracked counts opens, not segments.
type Counters struct {
	Grouped, Unattributed, Untracked uint64
}

// ErrBeforeSwitch leaves the active interval intact for the next successful poll.
var ErrBeforeSwitch = errors.New("TCP retransmission interval still open")

// ErrUnrecoverable means rotation could no longer establish a safe writer boundary.
var ErrUnrecoverable = errors.New("TCP retransmission observer requires restart")

// Reader is owned by one socket job. Recent seals the interval before Snapshot
// reads the independent cumulative counters. All operations are serialized.
type Reader interface {
	Recent(context.Context) (Interval, error)
	Snapshot() (Counters, error)
	Close()
}
